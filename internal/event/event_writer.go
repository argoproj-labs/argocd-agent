package event

import (
	"context"
	"encoding/json"
	"math"
	"math/rand/v2"
	"strings"
	"sync"
	"time"

	"github.com/argoproj-labs/argocd-agent/internal/event/targets"
	"github.com/argoproj-labs/argocd-agent/internal/grpcutil"
	"github.com/argoproj-labs/argocd-agent/internal/logging/logfields"
	"github.com/argoproj-labs/argocd-agent/pkg/api/grpc/eventstreamapi"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	format "github.com/cloudevents/sdk-go/binding/format/protobuf/v2"
	"github.com/cloudevents/sdk-go/binding/format/protobuf/v2/pb"
	cloudevents "github.com/cloudevents/sdk-go/v2"
	"github.com/sirupsen/logrus"
	"k8s.io/apimachinery/pkg/util/wait"
)

const (
	// maxEventRetries is the maximum number of times an event will be retried before giving up.
	maxEventRetries = math.MaxInt
)

type streamWriter interface {
	Send(*eventstreamapi.Event) error
	Context() context.Context
}

// EventWriter keeps track of the latest event for resources and sends them on a given gRPC stream.
// It resends the event with exponential backoff until the event is ACK'd and removed from its list.
type EventWriter struct {
	mu sync.RWMutex

	// key: resource name + UID
	// value: queue of unsent events for a resource
	// - acquire 'lock' before accessing
	unsentEvents map[string]*eventQueue

	// key: resource name + UID
	// value: sent event waiting for ACK
	// - acquire 'lock' before accessing
	sentEvents map[string]*eventMessage

	// target refers to the specified gRPC stream.
	target streamWriter

	// agentName is the name of the agent for which this EventWriter is responsible.
	agentName string

	// onDiscard is called when an event is discarded after exhausting retries.
	onDiscard func(eventType, resourceType string)

	// sendTransform rewrites an event on its way to the wire. It is set once,
	// when the writer is created, and never afterwards, so the send paths can
	// read it without taking mu. They must not take it: Remove holds mu while
	// locking a message, so locking mu under a message lock would invert the
	// order.
	sendTransform func(*cloudevents.Event) *cloudevents.Event

	log *logrus.Entry

	// baseLog is log Entry but without target field; baseLog is used to regenerate the 'log' field when the target changes via 'UpdateTarget'
	baseLog *logrus.Entry
}

type eventMessage struct {
	// when this lock is owned, never attempt to THEN acquire `eventWriter.mu`, as this will lead to a deadlock.
	// If you require `eventWriter.mu`, you must acquire that lock FIRST, before attempting to acquiring `mu` (to avoid deadlock)
	mu sync.RWMutex

	// latest event for a resource
	// - acquire 'lock' before accessing
	event *cloudevents.Event

	// retry sending the event after this time
	retryAfter *time.Time

	// config for exponential backoff
	backoff *wait.Backoff

	// track number of retries attempted
	retryCount int
}

// EventWriterOption configures an EventWriter at creation.
type EventWriterOption func(*EventWriter)

// WithSendTransform installs fn, applied to every event on its way to the
// wire. The writer keeps the event as it was added, so the transform runs
// afresh on each send and retry rather than being baked in when the event was
// queued. fn must not change the event's identity, which is what an ACK is
// matched against, nor modify the event it is given.
func WithSendTransform(fn func(*cloudevents.Event) *cloudevents.Event) EventWriterOption {
	return func(ew *EventWriter) { ew.sendTransform = fn }
}

// NewEventWriter creates a new EventWriter for the given target stream.
// If you create an EventWriter targeting the principal, an empty agentName
// should be used.
func NewEventWriter(agentName string, target streamWriter, baseLog *logrus.Entry, opts ...EventWriterOption) *EventWriter {
	ew := &EventWriter{
		unsentEvents: map[string]*eventQueue{},
		sentEvents:   map[string]*eventMessage{},
		target:       target,
		agentName:    agentName,
		baseLog:      baseLog,
		log:          baseLog.WithField(logfields.ClientAddr, grpcutil.AddressFromContext(target.Context())).WithField(logfields.Agent, agentName),
	}
	for _, opt := range opts {
		opt(ew)
	}
	return ew
}

// wireEvent renders ev for the wire, applying the send transform if one is
// installed.
func (ew *EventWriter) wireEvent(ev *cloudevents.Event) (*pb.CloudEvent, error) {
	if ew.sendTransform != nil {
		ev = ew.sendTransform(ev)
	}
	return format.ToProto(ev)
}

func (ew *EventWriter) UpdateTarget(target streamWriter) {
	ew.mu.Lock()
	defer ew.mu.Unlock()
	ew.target = target
	ew.log = ew.baseLog.
		WithField(logfields.ClientAddr, grpcutil.AddressFromContext(target.Context())).
		WithField(logfields.Agent, ew.agentName)

	// Reset retry timers so events in sentEvents are retried immediately on the new connection.
	// This is important for reconnection scenarios where the old connection died
	// and ACKs will never arrive, so we want to give events a fresh chance on the new stream.
	now := time.Now()
	for _, msg := range ew.sentEvents {
		msg.mu.Lock()
		msg.retryAfter = &now
		msg.mu.Unlock()
	}
}

func (ew *EventWriter) SetOnDiscard(fn func(eventType, resourceType string)) {
	ew.mu.Lock()
	defer ew.mu.Unlock()
	ew.onDiscard = fn
}

func (ew *EventWriter) Add(ev *cloudevents.Event) {
	resID := ResourceID(ev)
	ew.mu.Lock()
	defer ew.mu.Unlock()

	logCtx := ew.log.WithFields(logrus.Fields{
		"resource_id": ResourceID(ev),
		"event_id":    EventID(ev),
		"type":        ev.Type(),
	})

	defaultBackoff := wait.Backoff{
		Steps:    maxEventRetries,
		Duration: 5 * time.Second,
		Factor:   4,
		Jitter:   1,
		Cap:      2 * time.Minute, // never wait longer than 2 minutes
	}

	if resID == "" {
		logCtx.Error("resID was empty")
		return
	}

	// Once an app is being deleted, no other updates matter
	if ev.Type() == Delete.String() {
		delete(ew.sentEvents, resID)
		// Clear any existing unsent events and add only the DELETE event
		eq := newEventQueue()
		eq.add(&eventMessage{
			event:   ev,
			backoff: &defaultBackoff,
		}, logCtx)
		ew.unsentEvents[resID] = eq
		logCtx.Trace("cleared all events and added DELETE event")
		return
	}

	// Add to unsent queue with coalescing logic
	eq, exists := ew.unsentEvents[resID]
	if !exists {
		eq = newEventQueue()
		eq.add(&eventMessage{
			event:   ev,
			backoff: &defaultBackoff,
		}, logCtx)
		ew.unsentEvents[resID] = eq
		logCtx.Trace("added a new event to the event writer")
		return
	}

	// The queue's add() coalesces events of the same type.
	eq.add(&eventMessage{
		event:      ev,
		backoff:    &defaultBackoff,
		retryAfter: nil,
	}, logCtx)

	logCtx.Trace("updated an existing event in the event writer")
}

func (ew *EventWriter) Get(resID string) *eventMessage {
	ew.mu.RLock()
	defer ew.mu.RUnlock()

	// First check sent events (for retry)
	if sent, exists := ew.sentEvents[resID]; exists {
		return sent
	}

	// Then check unsent queue
	if eq, exists := ew.unsentEvents[resID]; exists {
		return eq.peek()
	}
	return nil
}

func (ew *EventWriter) Remove(ev *cloudevents.Event) {
	ew.mu.Lock()
	defer ew.mu.Unlock()

	// Remove the event only if it matches both the resourceID and eventID.
	resourceID := ResourceID(ev)
	incomingEventID := EventID(ev)

	// First, check and remove from sent events
	if sent, exists := ew.sentEvents[resourceID]; exists {
		sent.mu.RLock()
		sentEventID := EventID(sent.event)
		sent.mu.RUnlock()

		if sentEventID == incomingEventID {
			delete(ew.sentEvents, resourceID)
			return
		}
	}

	// If not in sent events, check unsent queue
	eq, exists := ew.unsentEvents[resourceID]
	if !exists {
		return
	}

	front := eq.peek()
	if front == nil {
		return
	}

	front.mu.RLock()
	frontEventID := EventID(front.event)
	front.mu.RUnlock()

	if frontEventID == incomingEventID {
		eq.pop()
		if eq.isEmpty() {
			delete(ew.unsentEvents, resourceID)
		}
	}
}

// SendWaitingEvents will periodically send the events waiting in the EventWriter.
// Note: This function will never return unless the context is done, and therefore
// should be started in a separate goroutine.
func (ew *EventWriter) SendWaitingEvents(ctx context.Context) {
	ew.mu.RLock()
	logCtx := ew.log
	ew.mu.RUnlock()

	logCtx.Info("Starting event writer")
	for {
		select {
		case <-ctx.Done():
			logCtx.Info("Shutting down event writer")
			return
		default:
			ew.mu.RLock()
			// Collect all resource IDs that have either unsent or sent events
			resourceIDs := make([]string, 0, len(ew.unsentEvents)+len(ew.sentEvents))
			for resID := range ew.unsentEvents {
				resourceIDs = append(resourceIDs, resID)
			}
			for resID := range ew.sentEvents {
				// Only add if not already in the list
				if _, exists := ew.unsentEvents[resID]; !exists {
					resourceIDs = append(resourceIDs, resID)
				}
			}
			ew.mu.RUnlock()

			// Shuffle so no resource is systematically starved
			rand.Shuffle(len(resourceIDs), func(i, j int) {
				resourceIDs[i], resourceIDs[j] = resourceIDs[j], resourceIDs[i]
			})

			for _, resourceID := range resourceIDs {
				ew.sendEvent(resourceID)
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// sendEvent determines whether to retry a sent event or send a new unsent event
func (ew *EventWriter) sendEvent(resID string) {
	// Check if there's a sent event awaiting retry
	ew.mu.RLock()
	sentMsg, hasSent := ew.sentEvents[resID]
	ew.mu.RUnlock()

	if hasSent {
		ew.retrySentEvent(resID, sentMsg)
	} else {
		ew.sendUnsentEvent(resID)
	}
}

// retrySentEvent handles retrying an event that was already sent but not yet acknowledged
func (ew *EventWriter) retrySentEvent(resID string, sentMsg *eventMessage) {
	ew.mu.RLock()
	logCtx := ew.log.WithFields(logrus.Fields{
		"method":      "retrySentEvent",
		"resource_id": resID,
	})

	// Re-verify the event is still in sentEvents
	currentSent, stillExists := ew.sentEvents[resID]
	// Create thread local copy of target under lock to avoid a data race with UpdateTarget.
	target := ew.target
	ew.mu.RUnlock()

	// If event was ACK'd between check and use, skip retry
	if !stillExists || currentSent != sentMsg {
		return
	}

	sentMsg.mu.Lock()

	// Check if it's time to retry
	if sentMsg.retryAfter != nil && sentMsg.retryAfter.After(time.Now()) {
		sentMsg.mu.Unlock()
		return
	}

	logCtx = logCtx.WithFields(logrus.Fields{
		"event_id":     EventID(sentMsg.event),
		"event_target": sentMsg.event.DataSchema(),
		"event_type":   sentMsg.event.Type(),
		"retry_count":  sentMsg.retryCount,
	})

	// Check if we've exhausted retries
	if sentMsg.retryCount >= maxEventRetries {
		logCtx.Warnf("Event failed after %d retries, giving up to unblock queue", sentMsg.retryCount)
		evType := strings.TrimPrefix(sentMsg.event.Type(), targets.TypePrefix+".")
		resType := sentMsg.event.DataSchema()
		sentMsg.mu.Unlock()

		// Remove from sentEvents to unblock the queue
		ew.mu.Lock()
		onDiscard := ew.onDiscard
		delete(ew.sentEvents, resID)
		ew.mu.Unlock()

		// call function provided by caller to handle the discarded event
		if onDiscard != nil {
			onDiscard(evType, resType)
		}
		return
	}

	logCtx.Trace("resending an event")

	// Increment retry count and schedule next retry BEFORE attempting send
	// This ensures proper backoff even when the send fails
	sentMsg.retryCount++
	retryAfter := time.Now().Add(sentMsg.backoff.Step())
	sentMsg.retryAfter = &retryAfter

	// Resend the event
	pev, err := ew.wireEvent(sentMsg.event)
	if err != nil {
		logCtx.Errorf("Could not wire event: %v\n", err)
		sentMsg.mu.Unlock()
		return
	}

	err = target.Send(&eventstreamapi.Event{Event: pev})
	sentMsg.mu.Unlock()

	if err != nil {
		logCtx.Errorf("Error while sending: %v\n", err)
		return
	}

	logCtx.Trace("event sent to target")
}

// scheduleRetry sets the next retry time for an event using exponential backoff
func (ew *EventWriter) scheduleRetry(eventMsg *eventMessage) {
	eventMsg.mu.Lock()
	defer eventMsg.mu.Unlock()
	retryAfter := time.Now().Add(eventMsg.backoff.Step())
	eventMsg.retryAfter = &retryAfter
}

// sendUnsentEvent pops an event from the unsent queue and sends it for the first time
func (ew *EventWriter) sendUnsentEvent(resID string) {
	ew.mu.Lock()
	logCtx := ew.log.WithFields(logrus.Fields{
		"method":      "sendUnsentEvent",
		"resource_id": resID,
	})

	// Pop event from unsent queue and atomically move to sent tracker
	eq, exists := ew.unsentEvents[resID]
	if !exists || eq.isEmpty() {
		ew.mu.Unlock()
		return
	}

	eventMsg := eq.pop()
	if eq.isEmpty() {
		delete(ew.unsentEvents, resID)
	}

	if eventMsg == nil {
		ew.mu.Unlock()
		return
	}

	target := Target(eventMsg.event)
	isFireAndForget := target == targets.EventAck || target == targets.Heartbeat
	if !isFireAndForget {
		// IMPORTANT: Set retryAfter *before* publishing into sentEvents.
		// We can have concurrent SendWaitingEvents loops (e.g. brief overlap during reconnect),
		// and without this, another goroutine can observe retryAfter==nil and immediately retry,
		// causing duplicate sends within the same second.
		//
		// Retry behavior:
		// On success: retry happens if ACK never arrives
		// On failure: retry happens after backoff
		ew.scheduleRetry(eventMsg)
		ew.sentEvents[resID] = eventMsg
	}
	// Create thread local copy of target under lock to avoid a data race with UpdateTarget.
	sendTarget := ew.target
	ew.mu.Unlock()

	// Send the event
	eventMsg.mu.Lock()
	logCtx = logCtx.WithFields(logrus.Fields{
		"event_id":     EventID(eventMsg.event),
		"event_target": eventMsg.event.DataSchema(),
		"event_type":   eventMsg.event.Type(),
	})

	if !isFireAndForget {
		SetSentAt(eventMsg.event)
	}

	pev, err := ew.wireEvent(eventMsg.event)
	eventMsg.mu.Unlock()

	if err != nil {
		logCtx.Errorf("Could not wire event: %v\n", err)
		return
	}

	// A Send() on the stream is actually not blocking.
	err = sendTarget.Send(&eventstreamapi.Event{Event: pev})
	if err != nil {
		logCtx.Errorf("Error while sending: %v\n", err)
		return
	}

	logCtx.Trace("event sent to target")

	if isFireAndForget {
		logCtx.Trace("Fire-and-forget event (ACK or heartbeat) removed from event writer")
	}
}

// eventWritersMap provides a thread-safe way to manage event writers.
type EventWritersMap struct {
	mu sync.RWMutex

	// key: AgentName
	// value: EventWriter for that agent
	// - acquire 'lock' before accessing
	eventWriters map[string]*EventWriter
}

func NewEventWritersMap() *EventWritersMap {
	return &EventWritersMap{
		eventWriters: make(map[string]*EventWriter),
	}
}

func (ewm *EventWritersMap) Get(agentName string) *EventWriter {
	ewm.mu.RLock()
	defer ewm.mu.RUnlock()

	eventWriter, exists := ewm.eventWriters[agentName]
	if exists {
		return eventWriter
	}

	return nil
}

func (ewm *EventWritersMap) Add(agentName string, eventWriter *EventWriter) {
	ewm.mu.Lock()
	defer ewm.mu.Unlock()

	ewm.eventWriters[agentName] = eventWriter
}

func (ewm *EventWritersMap) Remove(agentName string) {
	ewm.mu.Lock()
	defer ewm.mu.Unlock()

	delete(ewm.eventWriters, agentName)
}

// eventQueue is a queue of eventMessages where the items are coalesced by type.
type eventQueue struct {
	mu    sync.RWMutex
	items []*eventMessage
}

func newEventQueue() *eventQueue {
	return &eventQueue{
		items: []*eventMessage{},
	}
}

// add an item to the tail of the queue.
// If the item is the same type as the tail, replace the tail with the new item.
func (eq *eventQueue) add(ev *eventMessage, logCtx *logrus.Entry) {
	eq.mu.Lock()
	defer eq.mu.Unlock()

	eq.items = append(eq.items, ev)

	deduplicateEventMessageItems(&eq.items, logCtx)

}

// deduplicateEventMessageItems
// - Ensure you own the lock on the items parameter (e.g. via eq.mu.Lock()) before calling this function
func deduplicateEventMessageItems(items *[]*eventMessage, logCtx *logrus.Entry) {

	// key: Type() of event
	// value: (not used)
	haveWeSeenMsgWithType := make(map[string]bool, 0)

	// Work backwards through the list:
	// - Items at the end of the list are 'fresher', items at the beginning of the list are more stale
	// - We thus remove items early in the list in favour of those that are later in the list
	for idx := len(*items) - 1; idx >= 0; idx-- {
		item := (*items)[idx]

		myType := item.event.Type()

		// No de-duplication of events we can't guarantee are safe to de-duplicate
		if myType != StatusUpdate.String() && myType != SpecUpdate.String() {
			continue
		}

		// De-duplicate statusupdate and specupdate, as we know they are safe to de-duplicate
		if _, typePreviouslySeen := haveWeSeenMsgWithType[myType]; typePreviouslySeen {

			// If trace is enabled, log the removal of duplicate events
			if logCtx.Logger != nil && logCtx.Logger.IsLevelEnabled(logrus.TraceLevel) {
				stripLogCtx := logCtx.WithFields(logrus.Fields{
					"event_type":   myType,
					"event_id":     EventID(item.event),
					"event_target": item.event.DataSchema(),
				})

				if item.event.DataSchema() == targets.Application.String() {
					app := &v1alpha1.Application{}
					if err := item.event.DataAs(app); err == nil {
						specJSON, _ := json.Marshal(app.Spec)
						statusJSON, _ := json.Marshal(app.Status)
						stripLogCtx = stripLogCtx.WithFields(logrus.Fields{
							"app_spec":   string(specJSON),
							"app_status": string(statusJSON),
						})
					}
				}
				stripLogCtx.Trace("Stripping stale duplicate event from queue")
			}

			// Stale duplicate: a fresher same-type entry was retained when scanning from the tail.
			*items = append((*items)[:idx], (*items)[idx+1:]...)
		} else {
			// This is the first type we have seen the type, so add it to the map and continue without removal
			haveWeSeenMsgWithType[myType] = true
		}
	}

}

// peek the first item from the queue.
func (eq *eventQueue) peek() *eventMessage {
	eq.mu.RLock()
	defer eq.mu.RUnlock()
	if len(eq.items) == 0 {
		return nil
	}

	return eq.items[0]
}

// pop the first item from the queue.
func (eq *eventQueue) pop() *eventMessage {
	eq.mu.Lock()
	defer eq.mu.Unlock()
	if len(eq.items) == 0 {
		return nil
	}
	item := eq.items[0]
	eq.items = eq.items[1:]
	return item
}

func (eq *eventQueue) isEmpty() bool {
	eq.mu.RLock()
	defer eq.mu.RUnlock()
	return len(eq.items) == 0
}
