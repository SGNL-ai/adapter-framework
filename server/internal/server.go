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

package internal

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"sync"
	"time"

	framework "github.com/sgnl-ai/adapter-framework"
	api_adapter_v1 "github.com/sgnl-ai/adapter-framework/api/adapter/v1"
	"github.com/sgnl-ai/adapter-framework/pkg/connector"
	"github.com/sgnl-ai/adapter-framework/pkg/logs"
	"google.golang.org/grpc/codes"
	grpc_metadata "google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type AdapterGetPageFunc func(ctx context.Context, req *api_adapter_v1.GetPageRequest) (framework.Response, *entityReverseIdMapping)

// Server is an implementation of the AdapterServer gRPC service which
// delegates the implementation of the RPCs to high-level Adapter
// implementation based on a provided type, and translates and
// validates RPC requests and responses.
type Server struct {
	api_adapter_v1.UnimplementedAdapterServer

	// AdapterGetPageFuncs contains a map of wrapper functions that call the
	// GetPage function on the associated high-level Adapter implementation.
	// The key in this map should match the Supported Datasource Type
	// specified on the Adapter object created in SGNL.
	AdapterGetPageFuncs map[string]AdapterGetPageFunc

	// Tokens contains a list of SHA-256 digests (hex-encoded, see HashToken) of the valid
	// auth tokens for this server. Raw tokens are never kept in memory. This list is
	// populated when the server is created based on the JSON-encoded value in the file
	// located under the path contained in the `AUTH_TOKENS_PATH` environment variable and is
	// updated any time this file is modified.
	// This field must only be accessed for reading or writing while locking TokensMutex.
	Tokens []string

	// TokensMutex is the mutex that must be locked for every access to Tokens.
	TokensMutex sync.RWMutex

	// Logger is an optional logger that can be used throughout the server and passed to adapters
	// via the context in a GetPage request.
	Logger logs.Logger
}

func (s *Server) GetPage(ctx context.Context, req *api_adapter_v1.GetPageRequest) (*api_adapter_v1.GetPageResponse, error) {
	if err := s.validateAuthenticationToken(ctx); err != nil {
		return nil, err
	}

	if adapterGetPageFunc, ok := s.AdapterGetPageFuncs[req.Datasource.Type]; ok {
		adapterResponse, reverseMapping := adapterGetPageFunc(ctx, req)

		return getResponse(reverseMapping, &adapterResponse), nil
	}

	adapterErr := &api_adapter_v1.Error{
		Message: fmt.Sprintf("Unsupported datasource type provided: %s.", req.Datasource.Type),
		Code:    api_adapter_v1.ErrorCode_ERROR_CODE_INVALID_DATASOURCE_CONFIG,
	}

	return api_adapter_v1.NewGetPageResponseError(adapterErr), nil
}

// validateAuthenticationToken verifies the request has the correct token to access the
// adapter. Will return nil if the provided token matches any of the tokens
// specified in the file located at AUTH_TOKENS_PATH.
// Otherwise, will return an error.
func (s *Server) validateAuthenticationToken(ctx context.Context) error {
	metadata, ok := grpc_metadata.FromIncomingContext(ctx)
	if !ok {
		return status.Error(codes.Unauthenticated, "invalid or missing token")
	}

	requestTokens := metadata.Get("token")
	if len(requestTokens) != 1 {
		return status.Error(codes.Unauthenticated, "invalid or missing token")
	}

	requestDigest := []byte(HashToken(requestTokens[0]))

	s.TokensMutex.RLock()
	defer s.TokensMutex.RUnlock()

	// Compare against every stored digest in constant time and without returning early,
	// so the response time does not reveal how much of a digest matched or which entry matched.
	match := 0
	for _, token := range s.Tokens {
		match |= subtle.ConstantTimeCompare([]byte(token), requestDigest)
	}

	if match == 1 {
		return nil
	}

	return status.Error(codes.Unauthenticated, "invalid or missing token")
}

// HashToken returns the hex-encoded SHA-256 digest of the given auth token.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))

	return hex.EncodeToString(sum[:])
}

// RegisterAdapter registers a new high-level Adapter implementation with the server.
// The Config type parameter is the type of the config object that will be passed to
// the high-level Adapter implementation.
//
// If this function is called with the datasource type of an already-registered Adapter,
// it will return an error.
func RegisterAdapter[Config any](s *Server, datasourceType string, adapter framework.Adapter[Config]) error {
	// Check for duplicate datasource types
	if _, ok := s.AdapterGetPageFuncs[datasourceType]; ok {
		return fmt.Errorf("duplicate datasource type provided: %s", datasourceType)
	}

	s.AdapterGetPageFuncs[datasourceType] = func(ctx context.Context, req *api_adapter_v1.GetPageRequest) (framework.Response, *entityReverseIdMapping) {
		adapterRequest, reverseMapping, adapterErr := getAdapterRequest[Config](req)
		if adapterErr != nil {
			var adapterErrRetryAfter *time.Duration

			if adapterErr.RetryAfter != nil {
				d := adapterErr.RetryAfter.AsDuration()
				adapterErrRetryAfter = &d
			}

			return framework.NewGetPageResponseError(&framework.Error{
				Message:    adapterErr.Message,
				Code:       adapterErr.Code,
				RetryAfter: adapterErrRetryAfter,
			}), nil
		}

		if ci := req.Datasource.GetConnectorInfo(); ci != nil {
			newCtx, err := connector.WithContext(ctx, connector.ConnectorInfo{
				ID:       ci.Id,
				TenantID: ci.TenantId,
				ClientID: ci.ClientId,
			})
			if err != nil {
				return framework.NewGetPageResponseError(&framework.Error{
					Message: fmt.Sprintf("Error creating connector context, %v.", err),
					Code:    api_adapter_v1.ErrorCode_ERROR_CODE_INTERNAL,
				}), nil
			}
			ctx = newCtx
		}

		// Create a child logger with request fields and add it to the context.
		// Note: Cursor is intentionally not logged here to avoid exposing sensitive data
		// (URLs with secrets, usernames, group names, IDs, etc.).
		// Cursor fields should be selectively logged from individual adapters.
		if s.Logger != nil {
			requestLogger := s.Logger.With(
				logs.RequestPageSize(req.PageSize),
				logs.TenantID(req.TenantId),
				logs.ClientID(req.ClientId),
				logs.DatasourceAddress(req.Datasource.Address),
				logs.DatasourceID(req.Datasource.Id),
				logs.DatasourceType(req.Datasource.Type),
				logs.EntityID(req.Entity.Id),
				logs.EntityExternalID(req.Entity.ExternalId),
			)

			ctx = logs.NewContextWithLogger(ctx, requestLogger)
		}

		return adapter.GetPage(ctx, adapterRequest), reverseMapping
	}

	return nil
}
