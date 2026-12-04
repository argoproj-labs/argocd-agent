// Copyright 2025 The argocd-agent Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"testing"

	"github.com/argoproj-labs/argocd-agent/internal/auth"
	"github.com/stretchr/testify/require"
)

func TestValidateAuthTLSPairing(t *testing.T) {
	tests := []struct {
		name              string
		authMethod        string
		insecurePlaintext bool
		expectError       bool
		errorContains     string
	}{
		{
			name:              "valid: header auth with plaintext mode",
			authMethod:        auth.MethodHeader,
			insecurePlaintext: true,
			expectError:       false,
		},
		{
			name:              "valid: mtls auth with TLS mode",
			authMethod:        auth.MethodMTLS,
			insecurePlaintext: false,
			expectError:       false,
		},
		{
			name:              "valid: userpass auth with TLS mode",
			authMethod:        auth.MethodUserPass,
			insecurePlaintext: false,
			expectError:       false,
		},
		{
			name:              "valid: userpass auth with plaintext mode",
			authMethod:        auth.MethodUserPass,
			insecurePlaintext: true,
			expectError:       false,
		},
		{
			name:              "invalid: header auth without plaintext mode",
			authMethod:        auth.MethodHeader,
			insecurePlaintext: false,
			expectError:       true,
			errorContains:     "header-based authentication requires --insecure-plaintext=true",
		},
		{
			name:              "invalid: mtls auth with plaintext mode",
			authMethod:        auth.MethodMTLS,
			insecurePlaintext: true,
			expectError:       true,
			errorContains:     "mtls authentication cannot be used with --insecure-plaintext",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateAuthTLSPairing(tt.authMethod, tt.insecurePlaintext)

			if tt.expectError {
				require.Error(t, err)
				if tt.errorContains != "" {
					require.Contains(t, err.Error(), tt.errorContains)
				}
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestValidateHeaderAuthListenHost(t *testing.T) {
	tests := []struct {
		name        string
		authMethod  string
		listenHost  string
		expectError bool
	}{
		{name: "header auth on all interfaces by default", authMethod: auth.MethodHeader, listenHost: "", expectError: true},
		{name: "header auth on explicit loopback", authMethod: auth.MethodHeader, listenHost: "127.0.0.1"},
		{name: "header auth on explicit all interfaces", authMethod: auth.MethodHeader, listenHost: "0.0.0.0"},
		{name: "mtls auth on all interfaces by default", authMethod: auth.MethodMTLS, listenHost: ""},
		{name: "userpass auth on all interfaces by default", authMethod: auth.MethodUserPass, listenHost: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateHeaderAuthListenHost(tt.authMethod, tt.listenHost)

			if tt.expectError {
				require.ErrorContains(t, err, "header-based authentication requires an explicit --listen-host")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestIsLoopbackHost(t *testing.T) {
	tests := []struct {
		host     string
		loopback bool
	}{
		{host: "127.0.0.1", loopback: true},
		{host: "127.0.0.2", loopback: true},
		{host: "[::1]", loopback: true},
		{host: "[::]", loopback: false},
		{host: "localhost", loopback: true},
		{host: "", loopback: false},
		{host: "0.0.0.0", loopback: false},
		{host: "::", loopback: false},
		{host: "10.0.0.5", loopback: false},
		{host: "principal.example.com", loopback: false},
	}

	for _, tt := range tests {
		t.Run(tt.host, func(t *testing.T) {
			require.Equal(t, tt.loopback, isLoopbackHost(tt.host))
		})
	}
}
