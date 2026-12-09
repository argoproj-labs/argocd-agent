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

package event

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/argoproj-labs/argocd-agent/internal/event/targets"
	"github.com/sirupsen/logrus"

	cloudevents "github.com/cloudevents/sdk-go/v2"

	"github.com/argoproj-labs/argocd-agent/pkg/api/grpc/eventstreamapi"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
)

func TestEventWriter(t *testing.T) {
	es := NewEventSource("test")

	app1 := &v1alpha1.Application{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "app1",
			Namespace:       "test",
			ResourceVersion: "1",
			UID:             "1234",
		},
	}

	app2 := &v1alpha1.Application{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "app2",
			Namespace:       "test",
			ResourceVersion: "1",
			UID:             "1234",
		},
	}

	eventWriterLogger := logrus.StandardLogger().WithField("module", "EventWriter")

	t.Run("should add/update/remove events from the queue", func(t *testing.T) {
		fs := &fakeStream{}
		evSender := NewEventWriter("test", fs, eventWriterLogger)

		ev := es.ApplicationEvent(Create, app1)
		evSender.Add(ev)

		latestEvent := evSender.Get(ResourceID(ev))
		require.NotNil(t, latestEvent)
		require.Equal(t, latestEvent.event, ev)
		require.Nil(t, latestEvent.retryAfter)

		// Add a SpecUpdate event for the same resource
		app1.ResourceVersion = "2"
		newEv := es.ApplicationEvent(SpecUpdate, app1)
		evSender.Add(newEv)

		latestEvent = evSender.Get(ResourceID(ev))
		require.NotNil(t, latestEvent)
		require.Equal(t, latestEvent.event, ev)
		require.Nil(t, latestEvent.retryAfter)

		// Try removing an event with the same resourceID but different eventID.
		app1.ResourceVersion = "3"
		newEv = es.ApplicationEvent(SpecUpdate, app1)
		evSender.Remove(newEv)

		// The old event should not removed from the queue.
		latestEvent = evSender.Get(ResourceID(newEv))
		require.NotNil(t, latestEvent)
		require.Equal(t, latestEvent.event, ev)

		// The event will be removed only if both the resourceID and eventID matches.
		resID := ResourceID(ev)
		require.Equal(t, 2, len(evSender.unsentEvents[resID].items))
		evSender.Remove(ev)
		latestEvent = evSender.Get(resID)
		require.Equal(t, 1, len(evSender.unsentEvents[resID].items))
		require.NotEqual(t, ev, latestEvent.event)
	})

	t.Run("should handle events from multiple resources", func(t *testing.T) {
		fs := &fakeStream{}
		evSender := NewEventWriter("test", fs, eventWriterLogger)

		app1Events := []EventType{Create, SpecUpdate, Delete}
		app2Events := []EventType{Create, SpecUpdate, SpecUpdate, Delete}

		for v, e := range app2Events {
			app2.ResourceVersion = fmt.Sprintf("%d", v)
			evSender.Add(es.ApplicationEvent(e, app2))
		}

		for v, e := range app1Events {
			app1.ResourceVersion = fmt.Sprintf("%d", v)
			evSender.Add(es.ApplicationEvent(e, app1))
		}

		require.Len(t, evSender.unsentEvents, 2)
		latestApp1Event := evSender.Get(createResourceID(app1.ObjectMeta))
		require.NotNil(t, latestApp1Event)
		require.Equal(t, createEventID(app1.ObjectMeta), EventID(latestApp1Event.event))

		latestApp2Event := evSender.Get(createResourceID(app2.ObjectMeta))
		require.NotNil(t, latestApp2Event)
		require.Equal(t, createEventID(app2.ObjectMeta), EventID(latestApp2Event.event))
	})

	t.Run("should send waiting events to the stream", func(t *testing.T) {
		fs := &fakeStream{}
		evSender := NewEventWriter("test", fs, eventWriterLogger)

		ev := es.ApplicationEvent(Create, app1)
		resID := createResourceID(app1.ObjectMeta)
		evSender.Add(ev)

		// shouldn't send an event that is not being tracked
		evSender.sendEvent("random-id")
		require.Len(t, fs.events, 0)

		// shouldn't send an event that isn't past the retryAfter time.
		latestEvent := evSender.Get(resID)
		require.NotNil(t, latestEvent)
		retryAfter := time.Now().Add(1 * time.Hour)
		latestEvent.retryAfter = &retryAfter

		evSender.retrySentEvent(resID, latestEvent)
		require.Len(t, fs.events, 0)

		// should send a valid event to the stream
		retryAfter = time.Now().Add(-10 * time.Second)
		latestEvent.retryAfter = &retryAfter
		evSender.sendEvent(resID)
		require.Len(t, fs.events, 1)
		require.Equal(t, []string{createEventID(app1.ObjectMeta)}, fs.events[resID])
	})

	t.Run("should prioritize DELETE events and clear queue", func(t *testing.T) {
		fs := &fakeStream{}
		evSender := NewEventWriter("test", fs, eventWriterLogger)

		// Add Create and SpecUpdate events
		ev1 := es.ApplicationEvent(Create, app1)
		evSender.Add(ev1)

		app1.ResourceVersion = "2"
		ev2 := es.ApplicationEvent(SpecUpdate, app1)
		evSender.Add(ev2)

		resID := createResourceID(app1.ObjectMeta)
		require.NotNil(t, evSender.Get(resID))

		// Add DELETE event - should clear all previous events
		app1.ResourceVersion = "3"
		deleteEv := es.ApplicationEvent(Delete, app1)
		evSender.Add(deleteEv)

		// DELETE should be the only event in the queue
		latestEvent := evSender.Get(resID)
		require.NotNil(t, latestEvent)
		require.Equal(t, 1, len(evSender.unsentEvents))
		require.Equal(t, 1, len(evSender.unsentEvents[resID].items))
		require.Equal(t, Delete.String(), latestEvent.event.Type())

		// Sent events should also be cleared
		require.Empty(t, evSender.sentEvents)
	})

	t.Run("should handle concurrent adds and removes", func(t *testing.T) {
		fs := &fakeStream{}
		evSender := NewEventWriter("test", fs, eventWriterLogger)

		var wg sync.WaitGroup
		numGoroutines := 10
		numOpsPerGoroutine := 100

		// Concurrent adds
		for i := range numGoroutines {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				for j := range numOpsPerGoroutine {
					app := &v1alpha1.Application{
						ObjectMeta: metav1.ObjectMeta{
							Name:            fmt.Sprintf("app-%d", id),
							Namespace:       "test",
							ResourceVersion: fmt.Sprintf("%d", j),
							UID:             types.UID(fmt.Sprintf("%d", id)),
						},
					}
					ev := es.ApplicationEvent(SpecUpdate, app)
					evSender.Add(ev)
				}
			}(i)
		}

		// Concurrent removes
		for i := 0; i < numGoroutines/2; i++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				time.Sleep(10 * time.Millisecond)
				for j := 0; j < numOpsPerGoroutine/2; j++ {
					app := &v1alpha1.Application{
						ObjectMeta: metav1.ObjectMeta{
							Name:            fmt.Sprintf("app-%d", id),
							Namespace:       "test",
							ResourceVersion: fmt.Sprintf("%d", j),
							UID:             types.UID(fmt.Sprintf("%d", id)),
						},
					}
					ev := es.ApplicationEvent(SpecUpdate, app)
					evSender.Remove(ev)
				}
			}(i)
		}

		wg.Wait()

		// Should have events without panics or race conditions
		require.NotEmpty(t, evSender.unsentEvents)
	})

	t.Run("should move events from unsent to sent on first send", func(t *testing.T) {
		fs := &fakeStream{}
		evSender := NewEventWriter("test", fs, eventWriterLogger)

		ev := es.ApplicationEvent(Create, app1)
		resID := createResourceID(app1.ObjectMeta)
		evSender.Add(ev)

		// Event should be in unsent queue
		require.Contains(t, evSender.unsentEvents, resID)
		require.NotContains(t, evSender.sentEvents, resID)

		// Send the event
		evSender.sendEvent(resID)

		// Event should now be in sent map and removed from unsent
		require.NotContains(t, evSender.unsentEvents, resID)
		require.Contains(t, evSender.sentEvents, resID)
	})

	t.Run("should retry sent events with exponential backoff", func(t *testing.T) {
		fs := &fakeStream{}
		evSender := NewEventWriter("test", fs, eventWriterLogger)

		ev := es.ApplicationEvent(Create, app1)
		resID := createResourceID(app1.ObjectMeta)
		evSender.Add(ev)

		// Send the event once
		evSender.sendEvent(resID)
		require.Len(t, fs.events[resID], 1)

		// Get the sent event
		sentMsg := evSender.sentEvents[resID]
		require.NotNil(t, sentMsg)
		require.NotNil(t, sentMsg.retryAfter)
		require.Equal(t, 0, sentMsg.retryCount)

		// Try to retry immediately - should not send
		evSender.retrySentEvent(resID, sentMsg)
		require.Len(t, fs.events[resID], 1)

		// Set retryAfter to past time
		pastTime := time.Now().Add(-1 * time.Second)
		sentMsg.retryAfter = &pastTime

		// Now retry should work
		evSender.retrySentEvent(resID, sentMsg)
		require.Len(t, fs.events[resID], 2)
		require.Equal(t, 1, sentMsg.retryCount)
	})

	t.Run("should not send ACK events to sentEvents", func(t *testing.T) {
		fs := &fakeStream{}
		evSender := NewEventWriter("test", fs, eventWriterLogger)

		// Create an ACK event
		cev := cloudevents.NewEvent()
		cev.SetSource("test")
		cev.SetType(EventProcessed.String())
		cev.SetDataSchema(targets.EventAck.String())
		cev.SetExtension(eventID, "test-ack")
		cev.SetExtension(resourceID, "test-resource")

		evSender.Add(&cev)
		resID := "test-resource"

		// Send the ACK event
		evSender.sendEvent(resID)

		// ACK should not be in sentEvents (doesn't need ACK confirmation)
		require.NotContains(t, evSender.sentEvents, resID)
		require.Len(t, fs.events[resID], 1)
	})

	t.Run("should not send heartbeat events to sentEvents (fire-and-forget)", func(t *testing.T) {
		fs := &fakeStream{}
		evSender := NewEventWriter("test", fs, eventWriterLogger)

		// Create a heartbeat event using EventSource helper
		heartbeatEv := es.HeartbeatEvent(Ping)
		resID := ResourceID(heartbeatEv)

		evSender.Add(heartbeatEv)

		// Send the heartbeat event
		evSender.sendEvent(resID)

		// Heartbeat should not be in sentEvents (fire-and-forget, no ACK tracking)
		require.NotContains(t, evSender.sentEvents, resID)
		// But it should have been sent to the stream
		require.Len(t, fs.events[resID], 1)
	})

	t.Run("heartbeat events should not accumulate in sentEvents over time", func(t *testing.T) {
		fs := &fakeStream{}
		evSender := NewEventWriter("test", fs, eventWriterLogger)

		// Simulate multiple heartbeats being sent (like a real heartbeat interval)
		for range 10 {
			heartbeatEv := es.HeartbeatEvent(Ping)
			resID := ResourceID(heartbeatEv)
			evSender.Add(heartbeatEv)
			evSender.sendEvent(resID)
		}

		// sentEvents should be empty - no heartbeats should accumulate
		require.Empty(t, evSender.sentEvents, "Heartbeat events should not accumulate in sentEvents")
	})

	t.Run("should handle empty resource ID gracefully", func(t *testing.T) {
		fs := &fakeStream{}
		evSender := NewEventWriter("test", fs, eventWriterLogger)

		// Create an event manually with empty resourceID extension
		cev := cloudevents.NewEvent()
		cev.SetSource("test")
		cev.SetType(Create.String())
		cev.SetDataSchema(targets.Application.String())
		cev.SetExtension(eventID, "test-event-id")
		// Explicitly set resourceID to empty string
		cev.SetExtension(resourceID, "")

		evSender.Add(&cev)

		// Should not add event with empty resourceID
		require.Empty(t, evSender.unsentEvents)
	})

	t.Run("should handle Get for non-existent resource", func(t *testing.T) {
		fs := &fakeStream{}
		evSender := NewEventWriter("test", fs, eventWriterLogger)

		result := evSender.Get("non-existent-resource-id")
		require.Nil(t, result)
	})

	t.Run("should return sent event before checking unsent queue in Get", func(t *testing.T) {
		fs := &fakeStream{}
		evSender := NewEventWriter("test", fs, eventWriterLogger)

		// Reset app1 to version 1
		app1.ResourceVersion = "1"
		ev := es.ApplicationEvent(Create, app1)
		resID := createResourceID(app1.ObjectMeta)
		evSender.Add(ev)

		// Send the event (moves to sentEvents)
		evSender.sendEvent(resID)

		// Verify the sent event has version 1
		sentEventID := EventID(ev)
		require.Contains(t, sentEventID, "_1")

		// Add another event for the same resource with version 2
		app1.ResourceVersion = "2"
		ev2 := es.ApplicationEvent(SpecUpdate, app1)
		evSender.Add(ev2)

		// Get should return the sent event (version 1), not the unsent one (version 2)
		result := evSender.Get(resID)
		require.NotNil(t, result)
		resultEventID := EventID(result.event)
		require.Equal(t, sentEventID, resultEventID, "Should return sent event with version 1")
		require.Contains(t, resultEventID, "_1", "Returned event should be version 1")
	})

	t.Run("should handle SendWaitingEvents with context cancellation", func(t *testing.T) {
		fs := &fakeStream{}
		evSender := NewEventWriter("test", fs, eventWriterLogger)

		ev := es.ApplicationEvent(Create, app1)
		evSender.Add(ev)

		ctx, cancel := context.WithCancel(context.Background())

		// Start sending in background
		done := make(chan bool)
		go func() {
			evSender.SendWaitingEvents(ctx)
			done <- true
		}()

		// Give it time to send
		time.Sleep(200 * time.Millisecond)

		// Cancel context
		cancel()

		// Should return promptly
		select {
		case <-done:
			// Success - function returned
		case <-time.After(1 * time.Second):
			t.Fatal("SendWaitingEvents did not return after context cancellation")
		}
	})

	t.Run("should coalesce multiple updates for same resource", func(t *testing.T) {
		fs := &fakeStream{}
		evSender := NewEventWriter("test", fs, eventWriterLogger)

		resID := createResourceID(app1.ObjectMeta)

		// Add multiple updates
		for i := 1; i <= 5; i++ {
			app1.ResourceVersion = fmt.Sprintf("%d", i)
			ev := es.ApplicationEvent(SpecUpdate, app1)
			evSender.Add(ev)
		}

		// Should have coalesced to single event with latest version
		latestEvent := evSender.Get(resID)
		require.NotNil(t, latestEvent)
		eventID := EventID(latestEvent.event)
		require.Contains(t, eventID, "_5") // Should be version 5
	})
}

func TestDeduplicateEventMessageItems(t *testing.T) {
	es := NewEventSource("dedupe-test")
	app := &v1alpha1.Application{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "app",
			Namespace: "ns",
			UID:       "uid-a",
		},
	}
	testLog := logrus.NewEntry(logrus.New())

	eventMsg := func(evType EventType, resourceVersion string) *eventMessage {
		app.ResourceVersion = resourceVersion
		return &eventMessage{event: es.ApplicationEvent(evType, app)}
	}

	t.Run("empty slice", func(t *testing.T) {
		items := []*eventMessage{}
		deduplicateEventMessageItems(&items, testLog)
		require.Empty(t, items)
	})

	t.Run("single spec update unchanged", func(t *testing.T) {
		ev := eventMsg(SpecUpdate, "1")
		items := []*eventMessage{ev}
		deduplicateEventMessageItems(&items, testLog)
		require.Len(t, items, 1)
		require.Equal(t, EventID(ev.event), EventID(items[0].event))
	})

	t.Run("multiple spec updates keep only freshest", func(t *testing.T) {
		items := []*eventMessage{
			eventMsg(SpecUpdate, "1"),
			eventMsg(SpecUpdate, "2"),
			eventMsg(SpecUpdate, "3"),
		}
		deduplicateEventMessageItems(&items, testLog)
		require.Len(t, items, 1)
		require.Contains(t, EventID(items[0].event), "_3")
	})

	t.Run("multiple status updates keep only freshest", func(t *testing.T) {
		items := []*eventMessage{
			eventMsg(StatusUpdate, "10"),
			eventMsg(StatusUpdate, "20"),
		}
		deduplicateEventMessageItems(&items, testLog)
		require.Len(t, items, 1)
		require.Contains(t, EventID(items[0].event), "_20")
	})

	t.Run("spec and status updates both retained", func(t *testing.T) {
		items := []*eventMessage{
			eventMsg(SpecUpdate, "1"),
			eventMsg(StatusUpdate, "2"),
		}
		deduplicateEventMessageItems(&items, testLog)
		require.Len(t, items, 2)
		require.Equal(t, SpecUpdate.String(), items[0].event.Type())
		require.Equal(t, StatusUpdate.String(), items[1].event.Type())
	})

	t.Run("interleaved create leaves creates alone but dedupes spec updates", func(t *testing.T) {
		items := []*eventMessage{
			eventMsg(SpecUpdate, "1"),
			eventMsg(Create, "2"),
			eventMsg(SpecUpdate, "3"),
		}
		deduplicateEventMessageItems(&items, testLog)
		require.Len(t, items, 2)
		require.Equal(t, Create.String(), items[0].event.Type())
		require.Equal(t, SpecUpdate.String(), items[1].event.Type())
		require.Contains(t, EventID(items[1].event), "_3")
	})

	t.Run("does not dedupe event types other than spec or status update", func(t *testing.T) {
		items := []*eventMessage{
			eventMsg(Create, "1"),
			eventMsg(Create, "2"),
		}
		deduplicateEventMessageItems(&items, testLog)
		require.Len(t, items, 2)
		require.Contains(t, EventID(items[0].event), "_1")
		require.Contains(t, EventID(items[1].event), "_2")
	})

	t.Run("keeps latest of each deduped type when interleaved", func(t *testing.T) {
		items := []*eventMessage{
			eventMsg(SpecUpdate, "1"),
			eventMsg(SpecUpdate, "2"),
			eventMsg(StatusUpdate, "3"),
			eventMsg(SpecUpdate, "4"),
		}
		deduplicateEventMessageItems(&items, testLog)
		require.Len(t, items, 2)
		require.Equal(t, StatusUpdate.String(), items[0].event.Type())
		require.Contains(t, EventID(items[0].event), "_3")
		require.Equal(t, SpecUpdate.String(), items[1].event.Type())
		require.Contains(t, EventID(items[1].event), "_4")
	})
}

type fakeStream struct {
	mu     sync.RWMutex
	events map[string][]string
}

func (fs *fakeStream) Send(event *eventstreamapi.Event) error {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	ev, err := FromWire(event.Event)
	if err != nil {
		return err
	}

	if fs.events == nil {
		fs.events = map[string][]string{}
	}

	fs.events[ResourceID(ev.event)] = append(fs.events[ResourceID(ev.event)], EventID(ev.event))
	return nil
}

func (fs *fakeStream) Context() context.Context {
	return context.Background()
}

// cancelOnFirstSendStream cancels a context the first time Send is called, and
// counts how many sends happen in total.
type cancelOnFirstSendStream struct {
	mu     sync.Mutex
	sent   int
	cancel context.CancelFunc
}

func (s *cancelOnFirstSendStream) Send(_ *eventstreamapi.Event) error {
	s.mu.Lock()
	s.sent++
	first := s.sent == 1
	s.mu.Unlock()

	if first && s.cancel != nil {
		s.cancel()
	}
	return nil
}

func (s *cancelOnFirstSendStream) Context() context.Context {
	return context.Background()
}

func (s *cancelOnFirstSendStream) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sent
}

// A canceled SendWaitingEvents must stop within the pass it is in, not at the
// end of it. A pass covers every waiting resource, so a loop that only checked
// for cancellation at the top of the pass would keep writing to a target that
// a newer connection has since taken over.
func TestSendWaitingEvents_CancelStopsSendsWithinThePass(t *testing.T) {
	es := NewEventSource("test")
	eventWriterLogger := logrus.StandardLogger().WithField("module", "EventWriter")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	fs := &cancelOnFirstSendStream{cancel: cancel}
	evSender := NewEventWriter("test", fs, eventWriterLogger)

	const numEvents = 50
	for i := 0; i < numEvents; i++ {
		evSender.Add(es.ApplicationEvent(Create, &v1alpha1.Application{
			ObjectMeta: metav1.ObjectMeta{
				Name:            fmt.Sprintf("app-%d", i),
				Namespace:       "test",
				ResourceVersion: "1",
				UID:             types.UID(fmt.Sprintf("uid-%d", i)),
			},
		}))
	}

	done := make(chan struct{})
	go func() {
		evSender.SendWaitingEvents(ctx)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("SendWaitingEvents did not return after context cancellation")
	}

	require.Equal(t, 1, fs.count(),
		"the loop must stop at the first event after cancellation, not finish the pass")
}

// flakyStream counts sends and can report a failure, modelling a stream that
// has already gone away.
type flakyStream struct {
	mu   sync.Mutex
	sent int
	err  error
}

func (s *flakyStream) Send(_ *eventstreamapi.Event) error {
	s.mu.Lock()
	s.sent++
	s.mu.Unlock()
	return s.err
}

func (s *flakyStream) Context() context.Context { return context.Background() }

func (s *flakyStream) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sent
}

// probeStream reports when UpdateTarget reads its context. UpdateTarget does
// that under ew.mu, before it clears any retry deadline, so observing it tells
// us UpdateTarget got the writer lock.
type probeStream struct {
	flakyStream
	ctxRead chan struct{}
	once    sync.Once
}

func (s *probeStream) Context() context.Context {
	s.once.Do(func() { close(s.ctxRead) })
	return context.Background()
}

// A reconnect clears every pending event's retry deadline so the successor
// stream replays it immediately (see UpdateTarget). That only holds if a retry
// cannot slip between the two: a retry that captured the replaced target and
// then writes a fresh backoff deadline would undo the reset, and the successor
// would skip the event until that deadline expires, up to the backoff cap.
//
// So UpdateTarget must not be able to run while a retry sits between capturing
// its target and writing its deadline.
func TestEventWriter_ReconnectCannotInterleaveWithARetryInFlight(t *testing.T) {
	es := NewEventSource("test")
	app := &v1alpha1.Application{
		ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "ns", UID: types.UID("uid")},
	}

	oldStream := &flakyStream{err: fmt.Errorf("stream is gone")}
	newStream := &probeStream{ctxRead: make(chan struct{})}

	ew := NewEventWriter("agent", oldStream, logrus.NewEntry(logrus.StandardLogger()))

	ev := es.ApplicationEvent(SpecUpdate, app)
	resID := ResourceID(ev)
	due := time.Now().Add(-time.Second)
	msg := &eventMessage{
		event:      ev,
		retryAfter: &due,
		backoff: &wait.Backoff{
			Steps:    maxEventRetries,
			Duration: 5 * time.Second,
			Factor:   4,
			Cap:      2 * time.Minute,
		},
	}
	ew.sentEvents[resID] = msg

	// Holding the event lock parks the retry just past its target capture and
	// just before its deadline write. This is a steady state, not a race: the
	// retry stays there until the lock is released.
	msg.mu.Lock()

	retryDone := make(chan struct{})
	go func() { defer close(retryDone); ew.sendEvent(resID) }()
	time.Sleep(100 * time.Millisecond)

	updateDone := make(chan struct{})
	go func() { defer close(updateDone); ew.UpdateTarget(newStream) }()

	interleaved := false
	select {
	case <-newStream.ctxRead:
		interleaved = true
	case <-time.After(250 * time.Millisecond):
	}

	msg.mu.Unlock()
	<-retryDone
	<-updateDone

	require.False(t, interleaved,
		"UpdateTarget installed the replacement while a retry held a captured target, so that retry can overwrite the cleared deadline")

	// The reconnect has the last word, so the successor replays immediately.
	msg.mu.RLock()
	deadline := msg.retryAfter
	msg.mu.RUnlock()
	require.NotNil(t, deadline)
	require.False(t, deadline.After(time.Now()),
		"the event stays deferred for %v, so the replacement stream will not replay it promptly", time.Until(*deadline))
}
