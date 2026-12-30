// Copyright 2023 SGNL.ai, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/fsnotify/fsnotify"
	framework "github.com/sgnl-ai/adapter-framework"
	api_adapter_v1 "github.com/sgnl-ai/adapter-framework/api/adapter/v1"
	"github.com/sgnl-ai/adapter-framework/pkg/logs"
	"github.com/sgnl-ai/adapter-framework/server/internal"
)

type Server = internal.Server

// hashedTokenPrefix marks an entry of the auth tokens file as a precomputed, hex-encoded
// SHA-256 digest of a token instead of a raw token.
const hashedTokenPrefix = "sha256:"

// ServerOption are options for configuring the AdapterServer.
type ServerOption func(*serverConfig)

// serverConfig holds configuration options for the AdapterServer.
type serverConfig struct {
	logger logs.Logger
}

// WithLogger configures the server to use the provided logger.
// The logger must implement the logs.Logger interface.
func WithLogger(logger logs.Logger) ServerOption {
	return func(cfg *serverConfig) {
		cfg.logger = logger
	}
}

// New returns an AdapterServer that wraps the given high-level
// Adapter implementation with the Tokens field populated from the file
// which name is configured in the AUTH_TOKENS_PATH environment variable.
// The stop channel is used to signal when the file watcher should
// be closed and stop watching for file changes.
func New(
	stop <-chan struct{},
	opts ...ServerOption,
) api_adapter_v1.AdapterServer {
	authTokensPath, exists := os.LookupEnv("AUTH_TOKENS_PATH")
	if !exists {
		panic("AUTH_TOKENS_PATH environment variable not set")
	}

	cfg := &serverConfig{}
	for _, opt := range opts {
		opt(cfg)
	}

	return newWithAuthTokensPath(authTokensPath, stop, cfg.logger)
}

// RegisterAdapter registers a new high-level Adapter implementation with the server.
// The Config type parameter is the type of the config object that will be passed to
// the high-level Adapter implementation.
//
// If this function is called with the datasource type of an already-registered Adapter,
// it will return an error.
func RegisterAdapter[Config any](s api_adapter_v1.AdapterServer, datasourceType string, adapter framework.Adapter[Config]) error {
	internalServer, ok := s.(*internal.Server)
	if !ok {
		return errors.New("type assertion to *internal.Server failed")
	}

	return internal.RegisterAdapter(internalServer, datasourceType, adapter)
}

func newWithAuthTokensPath(
	authTokensPath string,
	stop <-chan struct{},
	logger logs.Logger,
) api_adapter_v1.AdapterServer {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		panic(fmt.Sprintf("failed to create file watcher: %v", err))
	}

	if err = watcher.Add(authTokensPath); err != nil {
		panic(fmt.Sprintf("failed to add path to file watcher: %v", err))
	}

	server := &internal.Server{
		Tokens:              getTokensFromPath(authTokensPath, logger),
		AdapterGetPageFuncs: make(map[string]internal.AdapterGetPageFunc),
		Logger:              logger,
	}

	go func(s *internal.Server) {
		for {
			select {
			case _, ok := <-watcher.Events:
				if !ok {
					// Channel was closed
					panic("file watcher channel closed")
				}

				s.TokensMutex.Lock()
				s.Tokens = getTokensFromPath(authTokensPath, logger)
				s.TokensMutex.Unlock()
			case err, ok := <-watcher.Errors:
				if !ok {
					// Channel was closed
					panic("file watcher channel closed")
				}

				// An error will be thrown in the event there are too many events, too small of a buffer,
				// etc. This indicates the watcher may no longer be functioning correctly, so we'll panic.
				watcher.Close()
				panic(fmt.Sprintf("file watcher error: %v", err))
			case <-stop:
				watcher.Close()

				return
			}
		}
	}(server)

	return server
}

// getTokensFromPath reads and parses the JSON encoded data located in the file at the given path.
// Each entry is either a raw token or a precomputed digest in the form "sha256:<hex>". Raw tokens
// are replaced by their SHA-256 digest (see internal.HashToken) so that raw tokens are not retained
// in memory. Precomputed digests are stored as-is (lowercased), so the file does not need to contain
// raw tokens. Entries with the "sha256:" prefix that are not a valid hex-encoded SHA-256 digest are
// skipped. Raw tokens are deprecated; if the file contains any, a deprecation message is logged
// with the number of raw entries.
// If the file does not exist or the file does not contain valid JSON, an empty slice is returned.
func getTokensFromPath(path string, logger logs.Logger) []string {
	jsonValidTokens, err := os.ReadFile(path)
	if err != nil {
		return nil
	}

	var validTokens *[]string

	if err := json.Unmarshal(jsonValidTokens, &validTokens); err != nil || validTokens == nil {
		return nil
	}

	hashedTokens := make([]string, 0, len(*validTokens))
	rawTokenCount := 0

	for i, token := range *validTokens {
		if !strings.HasPrefix(token, hashedTokenPrefix) {
			rawTokenCount++
		}

		digest, ok := tokenDigest(token)
		if !ok {
			// Only the position of the entry is logged, never its value.
			if logger != nil {
				logger.Error(
					"Skipping auth token entry with an invalid sha256 digest",
					logs.Field{Key: "tokenIndex", Value: i},
				)
			}

			continue
		}

		hashedTokens = append(hashedTokens, digest)
	}

	if rawTokenCount > 0 && logger != nil {
		logger.Info(
			"Auth tokens file contains raw tokens; raw tokens are deprecated, use sha256:<hex> digests",
			logs.Field{Key: "rawTokenCount", Value: rawTokenCount},
		)
	}

	return hashedTokens
}

// tokenDigest returns the hex-encoded SHA-256 digest for an entry of the auth tokens file.
// Entries prefixed with hashedTokenPrefix are treated as precomputed digests and must contain
// exactly sha256.Size hex-encoded bytes. Any other entry is treated as a raw token and hashed.
// Returns false if the entry has the prefix but is not a valid digest.
func tokenDigest(entry string) (string, bool) {
	digest, isHashed := strings.CutPrefix(entry, hashedTokenPrefix)
	if !isHashed {
		return internal.HashToken(entry), true
	}

	if len(digest) != hex.EncodedLen(sha256.Size) {
		return "", false
	}

	if _, err := hex.DecodeString(digest); err != nil {
		return "", false
	}

	return strings.ToLower(digest), true
}
