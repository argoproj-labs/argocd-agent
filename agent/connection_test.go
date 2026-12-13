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

package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/argoproj-labs/argocd-agent/internal/event"
	"github.com/argoproj-labs/argocd-agent/internal/grpcutil"
	"github.com/argoproj-labs/argocd-agent/pkg/api/grpc/eventstreamapi"
	"github.com/argoproj-labs/argocd-agent/pkg/types"
	"github.com/stretchr/testify/assert"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/client-go/rest"
)

// failingStream is an event stream whose Recv always fails with err.
type failingStream struct {
	grpc.ClientStream
	err error
}

func (s *failingStream) Recv() (*eventstreamapi.Event, error) { return nil, s.err }
func (s *failingStream) Send(*eventstreamapi.Event) error     { return nil }
func (s *failingStream) Context() context.Context             { return context.Background() }

func TestReceiverEndsStreamOnAnyRecvError(t *testing.T) {
	a, _ := newAgent(t)
	for _, recvErr := range []error{
		status.Error(codes.DeadlineExceeded, "context deadline exceeded"),
		status.Error(codes.ResourceExhausted, "too many streams"),
		status.Error(codes.Unavailable, "transport is closing"),
		io.EOF,
		fmt.Errorf("not a gRPC status"),
	} {
		t.Run(recvErr.Error(), func(t *testing.T) {
			err := a.receiver(&failingStream{err: recvErr})

			assert.True(t, errors.Is(err, grpcutil.ErrStreamEnded), "got %v", err)
			assert.True(t, errors.Is(err, recvErr), "got %v", err)
		})
	}
}

func TestReceiveEventsDisconnectsWhenTheStreamEnds(t *testing.T) {
	for _, code := range []codes.Code{codes.DeadlineExceeded, codes.ResourceExhausted, codes.Unavailable} {
		t.Run(code.String(), func(t *testing.T) {
			a, _ := newAgent(t)
			a.SetConnected(true)

			a.receiveEvents(log(), &failingStream{err: status.Error(code, "stream ended")})

			assert.False(t, a.IsConnected())
		})
	}
}

func TestResyncOnStart(t *testing.T) {
	a, _ := newAgent(t)
	a.emitter = event.NewEventSource("test")
	a.kubeClient.RestConfig = &rest.Config{}
	logCtx := log()

	t.Run("should return if the agent has already been synced", func(t *testing.T) {
		a.resyncedOnStart = true
		err := a.resyncOnStart(logCtx)
		assert.Nil(t, err)

		sendQ := a.queues.SendQ(defaultQueueName)
		assert.Zero(t, sendQ.Len())
	})

	t.Run("send resource resync request in autonomous mode", func(t *testing.T) {
		a.resyncedOnStart = false
		a.mode = types.AgentModeAutonomous
		err := a.resyncOnStart(logCtx)
		assert.Nil(t, err)

		sendQ := a.queues.SendQ(defaultQueueName)
		assert.Equal(t, 1, sendQ.Len())

		ev, shutdown := sendQ.Get()
		assert.False(t, shutdown)

		assert.Equal(t, event.EventRequestResourceResync.String(), ev.Type())
		assert.True(t, a.resyncedOnStart)
	})

	t.Run("send synced resource list request in managed mode", func(t *testing.T) {
		a.resyncedOnStart = false
		a.mode = types.AgentModeManaged
		err := a.resyncOnStart(logCtx)
		assert.Nil(t, err)

		sendQ := a.queues.SendQ(defaultQueueName)
		assert.Equal(t, 1, sendQ.Len())

		ev, shutdown := sendQ.Get()
		assert.False(t, shutdown)

		assert.Equal(t, event.SyncedResourceList.String(), ev.Type())
		assert.True(t, a.resyncedOnStart)
	})
}

func Test_requestResyncInFlight(t *testing.T) {
	a, _ := newAgent(t)
	a.emitter = event.NewEventSource("test")
	a.kubeClient.RestConfig = &rest.Config{}
	a.mode = types.AgentModeAutonomous
	logCtx := log()

	t.Run("skip the round while another one is in flight", func(t *testing.T) {
		a.resyncInFlight.Store(true)
		err := a.requestResync(logCtx)
		assert.Nil(t, err)
		assert.Zero(t, a.queues.SendQ(defaultQueueName).Len())
		a.resyncInFlight.Store(false)
	})

	t.Run("the in-flight flag is released after a completed round", func(t *testing.T) {
		err := a.requestResync(logCtx)
		assert.Nil(t, err)
		assert.Equal(t, 1, a.queues.SendQ(defaultQueueName).Len())
		assert.False(t, a.resyncInFlight.Load())
	})
}
