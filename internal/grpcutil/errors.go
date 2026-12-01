// Copyright 2024 The argocd-agent Authors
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

package grpcutil

import (
	"errors"
	"io"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ErrStreamEnded wraps the error a client stream's Recv returned. A gRPC client
// stream is finished once Recv returns an error, whatever its code, so the
// caller has to subscribe again.
var ErrStreamEnded = errors.New("event stream ended")

var reconnectableErrors map[codes.Code]bool = map[codes.Code]bool{
	codes.Unavailable:     true,
	codes.Unauthenticated: true,
	codes.Canceled:        true,
}

func NeedReconnectOnError(err error) bool {
	if errors.Is(err, ErrStreamEnded) || errors.Is(err, io.EOF) {
		return true
	}
	st, ok := status.FromError(err)
	if !ok {
		return false
	}
	if v, ok := reconnectableErrors[st.Code()]; ok && v {
		return true
	}
	// Handle stream termination errors (e.g., RST_STREAM) which come as codes.Internal
	// but indicate the transport layer closed the stream and reconnection is needed
	if st.Code() == codes.Internal && strings.Contains(st.Message(), "stream terminated") {
		return true
	}
	return false
}
