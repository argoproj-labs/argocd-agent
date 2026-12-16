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

package eventstream

import (
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/argoproj-labs/argocd-agent/internal/argocd/cluster"
	"github.com/argoproj-labs/argocd-agent/internal/event"
	"github.com/argoproj-labs/argocd-agent/internal/metrics"
	"github.com/argoproj-labs/argocd-agent/internal/queue"
	"github.com/argoproj-labs/argocd-agent/pkg/api/grpc/eventstreamapi"
	"github.com/argoproj-labs/argocd-agent/pkg/types"
	"github.com/argoproj-labs/argocd-agent/principal/apis/eventstream/mock"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	cloudevents "github.com/cloudevents/sdk-go/v2"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/sirupsen/logrus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/workqueue"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type statusCall struct {
	agentName string
	status    v1alpha1.ConnectionStatus
}

type fakeStatusUpdater struct {
	mu    sync.Mutex
	calls []statusCall
}

func (f *fakeStatusUpdater) SetAgentConnectionStatus(agentName string, status v1alpha1.ConnectionStatus, _ time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, statusCall{agentName: agentName, status: status})
}

func (f *fakeStatusUpdater) statusesFor(name string) []v1alpha1.ConnectionStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []v1alpha1.ConnectionStatus
	for _, c := range f.calls {
		if c.agentName == name {
			out = append(out, c.status)
		}
	}
	return out
}

// testMetrics is shared by every test in this package: PrincipalMetrics
// registers with the default prometheus registerer, which panics on a second
// registration of the same collector.
var testMetrics = metrics.NewPrincipalMetrics()

func Test_Subscribe(t *testing.T) {
	metric := testMetrics
	cluster := &cluster.Manager{}

	t.Run("Test send to subcription stream", func(t *testing.T) {
		qs := queue.NewSendRecvQueues()
		qs.Create("default")
		s := NewServer(qs, event.NewEventWritersMap(), metric, cluster)
		st := &mock.MockEventServer{
			AgentName: "default",
			AgentMode: string(types.AgentModeManaged),
		}

		logCtx := s.log()
		st.AddRecvHook(func(s *mock.MockEventServer) error {
			logCtx.WithField("component", "RecvHook").Tracef("Entry")
			ticker := time.NewTicker(500 * time.Millisecond)
			<-ticker.C
			ticker.Stop()
			logCtx.WithField("component", "RecvHook").Tracef("Exit")
			return io.EOF
		})
		emitter := event.NewEventSource("test")
		// qs.SendQ("default").Add(event.LegacyEvent{Type: event.EventAppAdded, Application: &v1alpha1.Application{
		// 	ObjectMeta: v1.ObjectMeta{Name: "foo", Namespace: "test"}},
		// })
		qs.SendQ("default").Add(emitter.ApplicationEvent(
			event.Create,
			&v1alpha1.Application{ObjectMeta: v1.ObjectMeta{Name: "foo", Namespace: "test"}},
		))
		qs.SendQ("default").Add(emitter.ApplicationEvent(
			event.Create,
			&v1alpha1.Application{ObjectMeta: v1.ObjectMeta{Name: "bar", Namespace: "test"}},
		))
		err := s.Subscribe(st)
		assert.Nil(t, err)
		assert.Equal(t, 0, int(st.NumRecv.Load()))
		assert.Equal(t, 2, int(st.NumSent.Load()))
	})
	t.Run("Test recv from subscription stream", func(t *testing.T) {
		qs := queue.NewSendRecvQueues()
		qs.Create("default")
		s := NewServer(qs, event.NewEventWritersMap(), metric, cluster)
		st := &mock.MockEventServer{AgentName: "default", Application: v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "foo",
				Namespace: "default",
			},
		}}
		numReceived := 0
		st.AddRecvHook(func(s *mock.MockEventServer) error {
			if numReceived >= 2 {
				return io.EOF
			}
			numReceived += 1
			return nil
		})
		err := s.Subscribe(st)
		require.NoError(t, err)
		require.True(t, qs.HasQueuePair("default"))
		assert.Equal(t, 2, int(st.NumRecv.Load()))
		assert.Equal(t, 0, int(st.NumSent.Load()))
	})

	t.Run("Test connection closed by peer", func(t *testing.T) {
		qs := queue.NewSendRecvQueues()
		qs.Create("default")
		s := NewServer(qs, event.NewEventWritersMap(), metric, cluster)
		st := &mock.MockEventServer{AgentName: "default"}
		st.AddRecvHook(func(s *mock.MockEventServer) error {
			return fmt.Errorf("some error")
		})
		err := s.Subscribe(st)
		assert.Nil(t, err)
		assert.Equal(t, 0, int(st.NumRecv.Load()))
		assert.Equal(t, 0, int(st.NumSent.Load()))
	})

	t.Run("Test no agent information in context", func(t *testing.T) {
		qs := queue.NewSendRecvQueues()
		qs.Create("default")
		s := NewServer(qs, event.NewEventWritersMap(), metric, cluster)
		st := &mock.MockEventServer{AgentName: ""}
		err := s.Subscribe(st)
		assert.Error(t, err)
	})

	t.Run("Test events being discarded for unmanaged agent", func(t *testing.T) {
		qs := queue.NewSendRecvQueues()
		qs.Create("default")
		s := NewServer(qs, event.NewEventWritersMap(), metric, cluster)
		st := &mock.MockEventServer{
			AgentName: "default",
			AgentMode: string(types.AgentModeAutonomous),
		}

		logCtx := s.log()
		st.AddRecvHook(func(s *mock.MockEventServer) error {
			logCtx.WithField("component", "RecvHook").Tracef("Entry")
			ticker := time.NewTicker(500 * time.Millisecond)
			<-ticker.C
			ticker.Stop()
			logCtx.WithField("component", "RecvHook").Tracef("Exit")
			return io.EOF
		})
		emitter := event.NewEventSource("test")
		qs.SendQ("default").Add(emitter.ApplicationEvent(
			event.Create,
			&v1alpha1.Application{ObjectMeta: v1.ObjectMeta{Name: "foo", Namespace: "test"}},
		))
		qs.SendQ("default").Add(emitter.ApplicationEvent(
			event.SpecUpdate,
			&v1alpha1.Application{ObjectMeta: v1.ObjectMeta{Name: "foo", Namespace: "test"}},
		))
		qs.SendQ("default").Add(emitter.ApplicationEvent(
			event.Delete,
			&v1alpha1.Application{ObjectMeta: v1.ObjectMeta{Name: "foo", Namespace: "test"}},
		))
		err := s.Subscribe(st)
		assert.Nil(t, err)
		assert.Equal(t, 0, int(st.NumRecv.Load()))
		assert.Equal(t, 1, int(st.NumSent.Load()))
	})
}

func TestSubscribe_SendErrorCancelsSubscribeCtx(t *testing.T) {
	clusterMgr := &cluster.Manager{}
	qs := queue.NewSendRecvQueues()
	qs.Create("agent-y")
	s := NewServer(qs, event.NewEventWritersMap(), nil, clusterMgr)

	st := &mock.MockEventServer{
		AgentName: "agent-y",
		AgentMode: string(types.AgentModeManaged),
	}

	recvGate := make(chan struct{})
	st.AddRecvHook(func(_ *mock.MockEventServer) error {
		<-recvGate
		return io.EOF
	})

	sendGate := make(chan struct{})
	st.AddSendHook(func(_ *mock.MockEventServer, _ *eventstreamapi.Event) error {
		<-sendGate
		return status.Error(codes.Unavailable, "transport is closing")
	})

	subscribeReturned := make(chan struct{})
	go func() {
		_ = s.Subscribe(st)
		close(subscribeReturned)
	}()

	var captured *client
	require.Eventually(t, func() bool {
		s.activeClientsMu.Lock()
		defer s.activeClientsMu.Unlock()
		captured = s.activeClients["agent-y"]
		return captured != nil
	}, time.Second, 10*time.Millisecond)

	emitter := event.NewEventSource("test")
	qs.SendQ("agent-y").Add(emitter.ApplicationEvent(
		event.Create,
		&v1alpha1.Application{ObjectMeta: v1.ObjectMeta{Name: "app", Namespace: "ns"}},
	))
	close(sendGate)

	select {
	case <-captured.ctx.Done():
	case <-time.After(3 * time.Second):
		close(recvGate)
		t.Fatal("Send error did not cancel Subscribe ctx within 3s")
	}

	close(recvGate)
	<-subscribeReturned
}

func Test_observeSubscribeSendErrors(t *testing.T) {
	t.Run("serializes concurrent Send calls on one stream", func(t *testing.T) {
		// Two SendWaitingEvents loops can target the same stream when an agent
		// reconnects before the principal has torn down its previous stream.
		// gRPC does not allow concurrent SendMsg on one stream, so the wrapper
		// must never let two Sends reach the underlying stream at once.
		s := NewServer(queue.NewSendRecvQueues(), event.NewEventWritersMap(), nil, &cluster.Manager{})
		c := &client{agentName: "agent-a", logCtx: logrus.NewEntry(logrus.New())}

		var inFlight, maxInFlight atomic.Int32
		st := &mock.MockEventServer{AgentName: "agent-a"}
		st.AddSendHook(func(_ *mock.MockEventServer, _ *eventstreamapi.Event) error {
			n := inFlight.Add(1)
			for {
				m := maxInFlight.Load()
				if n <= m || maxInFlight.CompareAndSwap(m, n) {
					break
				}
			}
			time.Sleep(time.Millisecond)
			inFlight.Add(-1)
			return nil
		})

		target := s.observeSubscribeSendErrors(c, st)

		const senders, sendsEach = 4, 20
		var wg sync.WaitGroup
		for range senders {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range sendsEach {
					require.NoError(t, target.Send(&eventstreamapi.Event{}))
				}
			}()
		}
		wg.Wait()

		assert.Equal(t, int32(1), maxInFlight.Load())
		assert.Equal(t, uint32(senders*sendsEach), st.NumSent.Load())
	})
}

func TestDisconnectAll(t *testing.T) {
	clusterMgr := &cluster.Manager{}

	t.Run("disconnects active agents", func(t *testing.T) {
		qs := queue.NewSendRecvQueues()
		qs.Create("agent-a")
		qs.Create("agent-b")
		s := NewServer(qs, event.NewEventWritersMap(), nil, clusterMgr)

		done := make(chan string, 2)
		// gate blocks recv hooks until released — simulates long-lived streams
		gate := make(chan struct{})

		for _, name := range []string{"agent-a", "agent-b"} {
			st := &mock.MockEventServer{AgentName: name}
			st.AddRecvHook(func(_ *mock.MockEventServer) error {
				<-gate
				return io.EOF
			})
			go func() {
				_ = s.Subscribe(st)
				done <- name
			}()
		}

		require.Eventually(t, func() bool {
			return s.ConnectedAgentCount() == 2
		}, time.Second, 10*time.Millisecond)

		s.DisconnectAll()
		// Unblock recv hooks so goroutines can exit
		close(gate)

		require.Eventually(t, func() bool {
			return s.ConnectedAgentCount() == 0
		}, time.Second, 10*time.Millisecond)

		<-done
		<-done
	})
}

func TestDisconnectAgent(t *testing.T) {
	t.Run("returns false for unknown agent", func(t *testing.T) {
		qs := queue.NewSendRecvQueues()
		s := NewServer(qs, event.NewEventWritersMap(), nil, &fakeStatusUpdater{})
		assert.False(t, s.DisconnectAgent("unknown"))
	})

	t.Run("disconnects a connected agent", func(t *testing.T) {
		qs := queue.NewSendRecvQueues()
		qs.Create("agent-a")
		statusUpdater := &fakeStatusUpdater{}
		s := NewServer(qs, event.NewEventWritersMap(), nil, statusUpdater)

		gate := make(chan struct{})
		done := make(chan struct{})
		st := &mock.MockEventServer{AgentName: "agent-a"}
		st.AddRecvHook(func(_ *mock.MockEventServer) error {
			<-gate
			return io.EOF
		})
		go func() {
			_ = s.Subscribe(st)
			close(done)
		}()

		require.Eventually(t, func() bool {
			return s.ConnectedAgentCount() == 1
		}, time.Second, 10*time.Millisecond)

		assert.True(t, s.DisconnectAgent("agent-a"))
		close(gate)

		require.Eventually(t, func() bool {
			return s.ConnectedAgentCount() == 0
		}, time.Second, 10*time.Millisecond)
		<-done

		statuses := statusUpdater.statusesFor("agent-a")
		assert.Contains(t, statuses, v1alpha1.ConnectionStatusFailed)
	})

	t.Run("returns false after agent already disconnected", func(t *testing.T) {
		qs := queue.NewSendRecvQueues()
		qs.Create("agent-a")
		s := NewServer(qs, event.NewEventWritersMap(), nil, &fakeStatusUpdater{})

		gate := make(chan struct{})
		done := make(chan struct{})
		st := &mock.MockEventServer{AgentName: "agent-a"}
		st.AddRecvHook(func(_ *mock.MockEventServer) error {
			<-gate
			return io.EOF
		})
		go func() {
			_ = s.Subscribe(st)
			close(done)
		}()

		require.Eventually(t, func() bool {
			return s.ConnectedAgentCount() == 1
		}, time.Second, 10*time.Millisecond)

		assert.True(t, s.DisconnectAgent("agent-a"))
		assert.False(t, s.DisconnectAgent("agent-a"))
		close(gate)
		<-done
	})
}

func TestAcceptCheck(t *testing.T) {
	clusterMgr := &cluster.Manager{}

	t.Run("rejects when check returns error", func(t *testing.T) {
		qs := queue.NewSendRecvQueues()
		qs.Create("default")
		s := NewServer(qs, event.NewEventWritersMap(), nil, clusterMgr,
			WithAcceptCheck(func(_ string) error {
				return fmt.Errorf("not accepting connections")
			}),
		)
		st := &mock.MockEventServer{AgentName: "default"}
		err := s.Subscribe(st)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not accepting connections")
		assert.Equal(t, 0, s.ConnectedAgentCount())
	})

	t.Run("accepts when check returns nil", func(t *testing.T) {
		qs := queue.NewSendRecvQueues()
		qs.Create("default")
		s := NewServer(qs, event.NewEventWritersMap(), nil, clusterMgr,
			WithAcceptCheck(func(_ string) error {
				return nil
			}),
		)
		st := &mock.MockEventServer{AgentName: "default"}
		st.AddRecvHook(func(_ *mock.MockEventServer) error {
			return io.EOF
		})
		err := s.Subscribe(st)
		require.NoError(t, err)
	})
}

func TestIsAgentConnected(t *testing.T) {
	clusterMgr := &cluster.Manager{}

	t.Run("returns false for unknown agent", func(t *testing.T) {
		qs := queue.NewSendRecvQueues()
		s := NewServer(qs, event.NewEventWritersMap(), nil, clusterMgr)

		assert.False(t, s.IsAgentConnected("unknown"))
	})

	t.Run("returns false for agent with queue but no stream", func(t *testing.T) {
		qs := queue.NewSendRecvQueues()
		qs.Create("agent-a")
		s := NewServer(qs, event.NewEventWritersMap(), nil, clusterMgr)

		assert.False(t, s.IsAgentConnected("agent-a"))
	})

	t.Run("returns true while agent has active stream", func(t *testing.T) {
		qs := queue.NewSendRecvQueues()
		qs.Create("agent-a")
		s := NewServer(qs, event.NewEventWritersMap(), nil, clusterMgr)

		gate := make(chan struct{})
		st := &mock.MockEventServer{AgentName: "agent-a"}
		st.AddRecvHook(func(_ *mock.MockEventServer) error {
			<-gate
			return io.EOF
		})
		go func() {
			_ = s.Subscribe(st)
		}()

		require.Eventually(t, func() bool {
			return s.ConnectedAgentCount() == 1
		}, 5*time.Second, 10*time.Millisecond)

		assert.True(t, s.IsAgentConnected("agent-a"))
		assert.False(t, s.IsAgentConnected("agent-b"))

		close(gate)
		require.Eventually(t, func() bool {
			return s.ConnectedAgentCount() == 0
		}, 5*time.Second, 10*time.Millisecond)

		assert.False(t, s.IsAgentConnected("agent-a"))
	})
}

func TestOnDisconnectConnectionStatus(t *testing.T) {
	t.Run("old connection disconnect does not overwrite new connection status", func(t *testing.T) {
		qs := queue.NewSendRecvQueues()
		qs.Create("agent-a")
		fakeStatusUpdater := &fakeStatusUpdater{}
		s := NewServer(qs, event.NewEventWritersMap(), nil, fakeStatusUpdater)

		blockOldConn := make(chan struct{})
		st1 := &mock.MockEventServer{AgentName: "agent-a"}
		st1.AddRecvHook(func(_ *mock.MockEventServer) error {
			<-blockOldConn
			return io.EOF
		})

		oldConnDone := make(chan struct{})
		go func() {
			_ = s.Subscribe(st1)
			close(oldConnDone)
		}()

		require.Eventually(t, func() bool {
			return s.ConnectedAgentCount() == 1
		}, 5*time.Second, 10*time.Millisecond)

		s.activeClientsMu.Lock()
		oldClient := s.activeClients["agent-a"]
		s.activeClientsMu.Unlock()
		require.NotNil(t, oldClient)

		blockNewConn := make(chan struct{})
		st2 := &mock.MockEventServer{AgentName: "agent-a"}
		st2.AddRecvHook(func(_ *mock.MockEventServer) error {
			<-blockNewConn
			return io.EOF
		})

		newConnDone := make(chan struct{})
		go func() {
			_ = s.Subscribe(st2)
			close(newConnDone)
		}()

		// Wait until the new connection has replaced the old one in activeClients
		require.Eventually(t, func() bool {
			s.activeClientsMu.Lock()
			defer s.activeClientsMu.Unlock()
			c, ok := s.activeClients["agent-a"]
			return ok && c != oldClient
		}, 5*time.Second, 10*time.Millisecond)

		// Tear down the old connection. Its onDisconnect must not emit a Failed
		// call because the new connection is still active.
		close(blockOldConn)
		<-oldConnDone

		assert.True(t, s.IsAgentConnected("agent-a"))
		for _, status := range fakeStatusUpdater.statusesFor("agent-a") {
			assert.NotEqual(t, v1alpha1.ConnectionStatusFailed, status,
				"stale onDisconnect must not set status to Failed while new connection is active")
		}

		// Tear down the new connection
		close(blockNewConn)
		<-newConnDone

		assert.False(t, s.IsAgentConnected("agent-a"))
		var hasFailed bool
		for _, status := range fakeStatusUpdater.statusesFor("agent-a") {
			if status == v1alpha1.ConnectionStatusFailed {
				hasFailed = true
			}
		}
		assert.True(t, hasFailed, "new connection teardown must emit a Failed status")
	})

	t.Run("onDisconnect fires only once per connection", func(t *testing.T) {
		qs := queue.NewSendRecvQueues()
		qs.Create("agent-b")
		fakeStatusUpdater := &fakeStatusUpdater{}
		s := NewServer(qs, event.NewEventWritersMap(), nil, fakeStatusUpdater)

		gate := make(chan struct{})
		st := &mock.MockEventServer{AgentName: "agent-b"}
		st.AddRecvHook(func(_ *mock.MockEventServer) error {
			<-gate
			return io.EOF
		})

		done := make(chan struct{})
		go func() {
			_ = s.Subscribe(st)
			close(done)
		}()

		require.Eventually(t, func() bool {
			return s.ConnectedAgentCount() == 1
		}, 5*time.Second, 10*time.Millisecond)

		close(gate)
		<-done

		assert.Equal(t, 0, s.ConnectedAgentCount())
		assert.False(t, s.IsAgentConnected("agent-b"))

		var failedCount int
		for _, status := range fakeStatusUpdater.statusesFor("agent-b") {
			if status == v1alpha1.ConnectionStatusFailed {
				failedCount++
			}
		}
		assert.Equal(t, 1, failedCount, "onDisconnect must fire exactly once")
	})
}

func init() {
	logrus.SetLevel(logrus.TraceLevel)
}

// waitClosed waits for ch with a local deadline, so a test that wedges fails
// with its own message instead of running into the package timeout.
func waitClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatalf("%s did not happen within 3s", what)
	}
}

// subscribeStream returns a stream for agentName whose Recv blocks until the
// returned release is called, and a release that is safe to call more than
// once. Release is also registered as cleanup, so a failing assertion cannot
// leave the Subscribe goroutine parked in its Recv hook.
func subscribeStream(t *testing.T, agentName string) (*mock.MockEventServer, func()) {
	t.Helper()
	gate := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(gate) }) }
	t.Cleanup(release)

	st := &mock.MockEventServer{
		AgentName: agentName,
		AgentMode: string(types.AgentModeManaged),
	}
	st.AddRecvHook(func(_ *mock.MockEventServer) error {
		<-gate
		return io.EOF
	})
	return st, release
}

// An agent that connects while the principal still holds its previous stream
// must preempt that previous client.
func TestSubscribe_PreemptsPreviousClientForSameAgent(t *testing.T) {
	statusUpdater := &fakeStatusUpdater{}
	qs := queue.NewSendRecvQueues()
	qs.Create("agent-p")
	s := NewServer(qs, event.NewEventWritersMap(), testMetrics, statusUpdater)

	connectedBefore := testutil.ToFloat64(testMetrics.AgentConnected)

	activeClient := func() *client {
		s.activeClientsMu.Lock()
		defer s.activeClientsMu.Unlock()
		return s.activeClients["agent-p"]
	}

	// Both streams belong to the same agent, as they would on a reconnect.
	first, releaseFirst := subscribeStream(t, "agent-p")
	firstReturned := make(chan struct{})
	go func() {
		_ = s.Subscribe(first)
		close(firstReturned)
	}()

	var firstClient *client
	require.Eventually(t, func() bool {
		firstClient = activeClient()
		return firstClient != nil
	}, time.Second, 10*time.Millisecond)

	// The agent reconnects while the first stream is still held.
	second, releaseSecond := subscribeStream(t, "agent-p")
	secondReturned := make(chan struct{})
	go func() {
		_ = s.Subscribe(second)
		close(secondReturned)
	}()

	// The previous client must be canceled, so its goroutines (including its
	// SendWaitingEvents loop) wind down.
	waitClosed(t, firstClient.ctx.Done(), "the reconnect canceling the previous client")

	// Releasing the first stream's Recv lets its Subscribe return.
	releaseFirst()
	waitClosed(t, firstReturned, "the preempted Subscribe returning")

	// A preempted client must give back the gauge it incremented, and no more.
	// The replacing client cancels its predecessor before it increments the
	// gauge, so the preempted connection's decrement can land first and the
	// expected value is only reached once the replacement is initialized.
	require.Eventually(t, func() bool {
		return testutil.ToFloat64(testMetrics.AgentConnected) == connectedBefore+1
	}, 3*time.Second, 10*time.Millisecond,
		"the preempted connection must decrement the gauge it incremented, and no more")

	// The newest client stays registered and connected.
	secondClient := activeClient()
	require.NotNil(t, secondClient)
	assert.NotSame(t, firstClient, secondClient)
	assert.NoError(t, secondClient.ctx.Err(), "the new client must not be canceled by the preemption")

	// Preempting the previous client must not report the agent as disconnected:
	// it is connected, on the new stream.
	assert.NotContains(t, statusUpdater.statusesFor("agent-p"), v1alpha1.ConnectionStatusFailed)

	releaseSecond()
	waitClosed(t, secondReturned, "the active Subscribe returning")
}

// The event writer's target must follow the active client: after a reconnect,
// events go to the stream that is now active and never to the one it replaced.
// Registration and UpdateTarget happen under one lock so the two cannot be
// ordered against each other.
func TestSubscribe_EventWriterTargetFollowsTheActiveClient(t *testing.T) {
	statusUpdater := &fakeStatusUpdater{}
	qs := queue.NewSendRecvQueues()
	qs.Create("agent-t")
	s := NewServer(qs, event.NewEventWritersMap(), testMetrics, statusUpdater)

	activeClient := func() *client {
		s.activeClientsMu.Lock()
		defer s.activeClientsMu.Unlock()
		return s.activeClients["agent-t"]
	}

	first, releaseFirst := subscribeStream(t, "agent-t")
	firstReturned := make(chan struct{})
	go func() {
		_ = s.Subscribe(first)
		close(firstReturned)
	}()

	var firstClient *client
	require.Eventually(t, func() bool {
		firstClient = activeClient()
		return firstClient != nil
	}, time.Second, 10*time.Millisecond)

	second, releaseSecond := subscribeStream(t, "agent-t")
	secondReturned := make(chan struct{})
	go func() {
		_ = s.Subscribe(second)
		close(secondReturned)
	}()

	// Let the preempted connection finish tearing down, so any send it still
	// had in flight would have landed by the time we check.
	waitClosed(t, firstClient.ctx.Done(), "the reconnect canceling the previous client")
	releaseFirst()
	waitClosed(t, firstReturned, "the preempted Subscribe returning")

	emitter := event.NewEventSource("test")
	qs.SendQ("agent-t").Add(emitter.ApplicationEvent(
		event.Create,
		&v1alpha1.Application{ObjectMeta: v1.ObjectMeta{Name: "app", Namespace: "ns"}},
	))

	require.Eventually(t, func() bool {
		return second.NumSent.Load() > 0
	}, 3*time.Second, 10*time.Millisecond, "the active stream received no events")
	assert.Equal(t, uint32(0), first.NumSent.Load(),
		"the replaced stream must never be written to")

	releaseSecond()
	waitClosed(t, secondReturned, "the active Subscribe returning")
}

// sendFuncFixture wires up the pieces sendFunc needs: a send queue, an event
// writer targeting st, and a client for agentName in the given mode.
func sendFuncFixture(t *testing.T, agentName, mode string) (*Server, *client, *mock.MockEventServer, *event.EventWriter) {
	t.Helper()

	qs := queue.NewSendRecvQueues()
	require.NoError(t, qs.Create(agentName))
	s := NewServer(qs, event.NewEventWritersMap(), testMetrics, &fakeStatusUpdater{})

	st := &mock.MockEventServer{AgentName: agentName, AgentMode: mode}
	c, err := s.newClientConnection(st.Context(), 0)
	require.NoError(t, err)
	t.Cleanup(c.cancelFn)

	ew := event.NewEventWriter(agentName, st, logrus.NewEntry(logrus.StandardLogger()))
	s.eventWriters.Add(agentName, ew)

	return s, c, st, ew
}

func newAppEvent(name string) *cloudevents.Event {
	return event.NewEventSource("test").ApplicationEvent(
		event.Create,
		&v1alpha1.Application{ObjectMeta: v1.ObjectMeta{Name: name, Namespace: "ns"}},
	)
}

// assertQueueClaimReleased fails unless the queue claim taken by Get has been
// released with Done. A workqueue swallows Add for an item it still considers
// in-flight, so re-adding the very same item only reaches the queue once the
// original claim is complete.
func assertQueueClaimReleased(t *testing.T, q workqueue.TypedRateLimitingInterface[*cloudevents.Event], ev *cloudevents.Event) {
	t.Helper()
	require.Equal(t, 0, q.Len(), "precondition: the queue should be drained")
	q.Add(ev)
	assert.Equal(t, 1, q.Len(),
		"the event's queue claim was never released, so the queue will not hand it out again")
}

func TestSendFunc_CancelAfterDequeueStillDeliversTheEvent(t *testing.T) {
	s, c, st, ew := sendFuncFixture(t, "agent-cancel", string(types.AgentModeManaged))

	ev := newAppEvent("app-cancel")
	q := s.queues.SendQ("agent-cancel")
	q.Add(ev)

	// Cancel the client connection. sendFunc should still deliver the event to the event writer.
	c.cancelFn()

	require.NoError(t, s.sendFunc(c, st))

	assert.NotNil(t, ew.Get(event.ResourceID(ev)),
		"the claimed event was lost instead of being handed to the event writer")
	assertQueueClaimReleased(t, q, ev)
}

// Discarding an event is still a completed claim: the queue has to be told,
// or that resource goes silent for the rest of the queue's life.
func TestSendFunc_DiscardedEventReleasesItsQueueClaim(t *testing.T) {
	s, c, st, ew := sendFuncFixture(t, "agent-discard", string(types.AgentModeAutonomous))

	// Only Update events are valid for an autonomous agent, so a Create is
	// discarded rather than forwarded.
	ev := newAppEvent("app-discard")
	q := s.queues.SendQ("agent-discard")
	q.Add(ev)

	require.NoError(t, s.sendFunc(c, st))

	assert.Nil(t, ew.Get(event.ResourceID(ev)),
		"an event discarded for an autonomous agent must not reach the event writer")
	assertQueueClaimReleased(t, q, ev)
}

// A client that has been replaced must not report the agent as connected. Its
// Subscribe goroutine can still be sitting in front of the status write when the
// replacement takes over, and SetAgentConnectionStatus overwrites unconditionally,
// so an unguarded write would leave a Successful that outlives the connection it
// describes.
func TestSetConnectionStatus_ReplacedClientDoesNotReportConnected(t *testing.T) {
	statusUpdater := &fakeStatusUpdater{}
	qs := queue.NewSendRecvQueues()
	require.NoError(t, qs.Create("agent-r"))
	s := NewServer(qs, event.NewEventWritersMap(), testMetrics, statusUpdater)

	replaced := &client{agentName: "agent-r", logCtx: logrus.NewEntry(logrus.StandardLogger())}
	replacement := &client{agentName: "agent-r", logCtx: logrus.NewEntry(logrus.StandardLogger())}

	// The replacement owns the agent, as it would after preempting its predecessor.
	s.activeClientsMu.Lock()
	s.activeClients["agent-r"] = replacement
	s.activeClientsMu.Unlock()

	// The replacement reported Failed on its way out.
	s.setConnectionStatus(replacement, v1alpha1.ConnectionStatusFailed, time.Now())

	// The predecessor now reaches its own status write, late.
	s.setConnectionStatus(replaced, v1alpha1.ConnectionStatusSuccessful, time.Now())

	assert.Equal(t,
		[]v1alpha1.ConnectionStatus{v1alpha1.ConnectionStatusFailed},
		statusUpdater.statusesFor("agent-r"),
		"a replaced client reported the agent as connected after its replacement reported Failed")
}
