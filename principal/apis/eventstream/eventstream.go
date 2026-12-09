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
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/argoproj-labs/argocd-agent/internal/event"
	"github.com/argoproj-labs/argocd-agent/internal/event/targets"
	"github.com/argoproj-labs/argocd-agent/internal/grpcutil"
	"github.com/argoproj-labs/argocd-agent/internal/logging"
	"github.com/argoproj-labs/argocd-agent/internal/logging/logfields"
	"github.com/argoproj-labs/argocd-agent/internal/metrics"
	"github.com/argoproj-labs/argocd-agent/internal/queue"
	"github.com/argoproj-labs/argocd-agent/internal/session"
	"github.com/argoproj-labs/argocd-agent/pkg/api/grpc/eventstreamapi"
	"github.com/argoproj-labs/argocd-agent/pkg/types"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/sirupsen/logrus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	format "github.com/cloudevents/sdk-go/binding/format/protobuf/v2"
)

var _ eventstreamapi.EventStreamServer = &Server{}

// clusterStatusUpdater is the subset of cluster.Manager used by the Server.
type clusterStatusUpdater interface {
	SetAgentConnectionStatus(agentName string, status v1alpha1.ConnectionStatus, modifiedAt time.Time)
}

// Server:
// - Reads Application CR events from GRPC stream and writes them to the relevant agent receive queue (the 'inbox') in 'queues' for processing (see recvFunc)
// - Reads Application CR events from agent send queue in 'queues' (the 'outbox'), and writes to GRPC stream (see sendFunc)
//
// Server implements the pkg/api/grpc/evenstreamapi/EventStreamServer interface
//
// Server is only used by principal.
type Server struct {
	eventstreamapi.UnimplementedEventStreamServer

	options *ServerOptions
	queues  queue.QueuePair

	eventWriters *event.EventWritersMap

	metrics    *metrics.PrincipalMetrics
	clusterMgr clusterStatusUpdater

	// activeClients tracks active client connections keyed by agent name.
	// Used by DisconnectAll and to guard against stale cleanup races.
	activeClients   map[string]*client
	activeClientsMu sync.Mutex

	// statusMu serializes connection status writes, so that a replaced client
	// cannot land its status after the client that replaced it. It is a
	// separate lock from activeClientsMu because a status write reaches Redis,
	// and blocking the client registry on that would stall every reconnect,
	// disconnect and liveness check for the duration of the round trip.
	statusMu sync.Mutex
}

// AcceptCheck is called at the start of Subscribe to decide whether to accept
// the agent connection. Return a non-nil error to reject with that status.
type AcceptCheck func(agentName string) error

const (
	eventWriterSendErrorReasonContextCanceled  = "context-canceled"
	eventWriterSendErrorReasonTransportClosing = "transport-closing"
	eventWriterSendErrorReasonOther            = "other"
)

type sendErrorObservingSubscribeServer struct {
	eventstreamapi.EventStream_SubscribeServer
	onSendError func(error)

	// sendMu serializes Send. When an agent reconnects while the principal still
	// holds its previous stream, the previous SendWaitingEvents loop keeps running
	// until its client context is canceled, and it sends to the EventWriter's
	// current target, which is this stream. gRPC does not allow concurrent SendMsg
	// on one stream: two senders blocked on the stream's write quota can lose a
	// wakeup, and one of them then waits until the stream ends while holding the
	// event's lock in retrySentEvent. The other loop blocks on that lock, and the
	// stream stays open without delivering another event.
	sendMu sync.Mutex
}

func (s *sendErrorObservingSubscribeServer) Send(ev *eventstreamapi.Event) error {
	s.sendMu.Lock()
	err := s.EventStream_SubscribeServer.Send(ev)
	s.sendMu.Unlock()
	if err != nil && s.onSendError != nil {
		s.onSendError(err)
	}
	return err
}

type ServerOptions struct {
	MaxStreamDuration time.Duration
	notifyOnConnect   chan types.Agent
	acceptCheck       AcceptCheck

	logger *logging.CentralizedLogger
}

type ServerOption func(o *ServerOptions)

type client struct {
	ctx       context.Context
	cancelFn  context.CancelFunc
	logCtx    *logrus.Entry
	agentName string
	start     time.Time
	// lock must be owned before read/writing to 'end' var
	end            time.Time
	lock           sync.RWMutex
	disconnectOnce sync.Once
}

func WithMaxStreamDuration(d time.Duration) ServerOption {
	return func(o *ServerOptions) {
		o.MaxStreamDuration = d
	}
}

func WithNotifyOnConnect(notify chan types.Agent) ServerOption {
	return func(o *ServerOptions) {
		o.notifyOnConnect = notify
	}
}

func WithAcceptCheck(fn AcceptCheck) ServerOption {
	return func(o *ServerOptions) {
		o.acceptCheck = fn
	}
}

func WithLogger(logger *logging.CentralizedLogger) ServerOption {
	return func(o *ServerOptions) {
		o.logger = logger
	}
}

// NewServer returns a new AppStream server instance with the given options
func NewServer(queues queue.QueuePair, eventWriters *event.EventWritersMap, metrics *metrics.PrincipalMetrics, clusterMgr clusterStatusUpdater, opts ...ServerOption) *Server {
	options := &ServerOptions{}
	for _, o := range opts {
		o(options)
	}

	if options.logger == nil {
		options.logger = logging.GetDefaultLogger()
	}

	return &Server{
		queues:        queues,
		options:       options,
		eventWriters:  eventWriters,
		metrics:       metrics,
		clusterMgr:    clusterMgr,
		activeClients: make(map[string]*client),
	}
}

// newClientConnection returns a new client object to be used to read from and
// send to the subscription stream.
func (s *Server) newClientConnection(ctx context.Context, timeout time.Duration) (*client, error) {
	c := &client{}

	agentName, err := session.ClientIDFromContext(ctx)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	c.agentName = agentName

	c.logCtx = logrus.WithFields(logrus.Fields{
		logfields.Method: "Subscribe",
		logfields.Client: c.agentName,
	})

	// The stream can have on optional expiry time
	if timeout > 0 {
		c.logCtx.Tracef("StreamContext expires in %v", timeout)
		c.ctx, c.cancelFn = context.WithTimeout(ctx, timeout)
	} else {
		c.logCtx.Trace("StreamContext does not expire ")
		c.ctx, c.cancelFn = context.WithCancel(ctx)
	}
	c.start = time.Now()

	c.logCtx.Info("An agent connected to the subscription stream")
	return c, nil
}

func classifyEventWriterSendError(err error) string {
	if errors.Is(err, context.Canceled) || status.Code(err) == codes.Canceled {
		return eventWriterSendErrorReasonContextCanceled
	}
	if grpcutil.NeedReconnectOnError(err) {
		return eventWriterSendErrorReasonTransportClosing
	}
	return eventWriterSendErrorReasonOther
}

func (s *Server) observeSubscribeSendErrors(c *client, subs eventstreamapi.EventStream_SubscribeServer) eventstreamapi.EventStream_SubscribeServer {
	return &sendErrorObservingSubscribeServer{
		EventStream_SubscribeServer: subs,
		onSendError: func(err error) {
			reason := classifyEventWriterSendError(err)
			if s.metrics != nil {
				s.metrics.EventWriterSendErrors.WithLabelValues(c.agentName, reason).Inc()
			}
			if reason == eventWriterSendErrorReasonContextCanceled || reason == eventWriterSendErrorReasonTransportClosing {
				c.logCtx.WithError(err).WithField("reason", reason).Info("Event writer send error requires reconnect")
				c.cancelFn()
			}
		},
	}
}

// setConnectionStatus records the agent's connection status on behalf of client
// c, but only while c is still the agent's active client.
//
// The ownership check alone is not enough: without serialization, a client that
// passed the check before being replaced could still land its write after its
// replacement's, leaving a status that contradicts reality until something else
// writes. Holding statusMu across the check and the write orders the two, so the
// write that lands last is always the one whose check was most recent.
func (s *Server) setConnectionStatus(c *client, status v1alpha1.ConnectionStatus, at time.Time) {
	s.statusMu.Lock()
	defer s.statusMu.Unlock()

	s.activeClientsMu.Lock()
	isActive := s.activeClients[c.agentName] == c
	s.activeClientsMu.Unlock()

	if !isActive {
		return
	}

	s.clusterMgr.SetAgentConnectionStatus(c.agentName, status, at)
}

// onDisconnect must be called whenever client c disconnects from the stream
func (s *Server) onDisconnect(c *client) {
	c.disconnectOnce.Do(func() {
		c.lock.Lock()
		c.end = time.Now()
		c.lock.Unlock()

		// Only mark the agent as disconnected if no newer connection has already replaced this client in the active set.
		// this is to avoid a race condition where a stale goroutine's late cleanup overwrites a newer connection's
		// "Successful" status with "Failed".
		s.setConnectionStatus(c, v1alpha1.ConnectionStatusFailed, c.end)
	})
}

// recvFunc retrieves exactly one message from the client c on the event stream
// sub. The function will block until a message is available on the stream.
//
// This function must NOT be called concurrently.
//
// On success, it adds the message in cloudevents format to the internal event
// queue for further processing and returns nil.
//
// Any error that occurs during receive or processing will be returned to the
// caller.
func (s *Server) recvFunc(c *client, subs eventstreamapi.EventStream_SubscribeServer) error {
	logCtx := c.logCtx.WithField("direction", "recv")
	logCtx.Tracef("Waiting to receive from channel")
	streamEvent, err := subs.Recv()
	if err != nil {
		if err == io.EOF {
			logCtx.Tracef("Remote end hung up")
		} else {
			st, ok := status.FromError(err)
			if ok {
				if st.Code() != codes.DeadlineExceeded && st.Code() != codes.Canceled {
					logCtx.WithError(err).Error("Error receiving application update")
				} else if st.Code() == codes.Canceled {
					logCtx.Trace("Context was canceled")
				}
			} else {
				logCtx.WithError(err).Error("Unknown error")
			}
		}
		return err
	}
	if streamEvent == nil || streamEvent.Event == nil {
		return fmt.Errorf("invalid wire transmission")
	}

	app := &v1alpha1.Application{}
	proj := &v1alpha1.AppProject{}
	resResp := &event.ResourceResponse{}
	redisResp := &event.RedisResponse{}
	incomingEvent, err := format.FromProto(streamEvent.Event)
	if err != nil {
		return fmt.Errorf("could not unserialize event from wire: %w", err)
	}

	logCtx = logCtx.WithFields(logrus.Fields{
		"resource_id":  event.ResourceID(incomingEvent),
		"event_id":     event.EventID(incomingEvent),
		"event_target": incomingEvent.DataSchema(),
		"event_type":   incomingEvent.Type(),
		"agent_name":   c.agentName,
	})

	switch event.Target(incomingEvent) {
	case targets.Application:
		err = incomingEvent.DataAs(app)
	case targets.AppProject:
		err = incomingEvent.DataAs(proj)
	case targets.Resource:
		err = incomingEvent.DataAs(resResp)
	case targets.Redis:
		err = incomingEvent.DataAs(redisResp)
		if err != nil {
			logCtx = logCtx.WithField("connectionUUID", redisResp.ConnectionUUID)
		}
		logCtx.Tracef("Received redis response in recvFunc")
	}

	if err != nil {
		return fmt.Errorf("could not unserialize app data from wire: %w", err)
	}

	logging.LogEventReceived(logCtx, incomingEvent)

	q := s.queues.RecvQ(c.agentName)
	if q == nil {
		return fmt.Errorf("panic: no recvq for agent %s", c.agentName)
	}

	if event.Target(incomingEvent) == targets.EventAck {
		logCtx.Trace("Received an ACK")
		eventWriter := s.eventWriters.Get(c.agentName)
		if eventWriter == nil {
			return fmt.Errorf("panic: event writer not found for agent %s", c.agentName)
		}
		eventWriter.Remove(incomingEvent)
		logCtx.Trace("Removed the ACK from the event writer")
		return nil
	}

	q.Add(incomingEvent)

	return nil
}

// sendFunc gets the next event from the internal event queue, transforms it
// into wire format and sends it via the eventstream sub to client c. The
// function will block until there is an event on the internal event queue.
//
// This function must NOT be called concurrently.
//
// If an error occurs, it will be returned to the caller. Otherwise, nil is
// returned.
func (s *Server) sendFunc(c *client, subs eventstreamapi.EventStream_SubscribeServer) error {
	logCtx := c.logCtx.WithField("direction", "send")
	q := s.queues.SendQ(c.agentName)
	if q == nil {
		return fmt.Errorf("panic: no sendq for agent %s", c.agentName)
	}

	// Get() is blocking until there is at least one item in the
	// queue.
	logCtx.Tracef("Waiting to grab an item from the queue")
	ev, shutdown := queue.GetWithContext(q, c.ctx)
	if shutdown {
		return fmt.Errorf("sendq shutdown in progress")
	}

	if ev == nil {
		// GetWithContext only yields a nil event when it gave up waiting
		// because c.ctx was cancelled before an item could be claimed.
		if c.ctx.Err() != nil {
			return c.ctx.Err()
		}
		return fmt.Errorf("panic: nil item in queue")
	}

	// The event is now in the queue's processing set. Release it on every path
	// out of here, including the ones that discard the event: an unreleased
	// claim leaks for the lifetime of the queue, makes any re-add of this same
	// event a no-op, and blocks a draining shutdown.
	defer q.Done(ev)

	// A cancelled c.ctx is deliberately not an early return from here on: this
	// connection may have been preempted by a reconnect (see Subscribe), and
	// the event writer is shared per-agent and outlives the connection, so
	// handing the event over still delivers it on the successor stream.

	logCtx.WithField("event_target", ev.DataSchema()).WithField("event_type", ev.Type()).Trace("Grabbed an item")

	mode, err := session.ClientModeFromContext(c.ctx)
	if err != nil {
		return fmt.Errorf("unable to determine agent mode: %w", err)
	}

	if types.AgentModeFromString(mode) != types.AgentModeManaged {
		// Only Update events are valid for unmanaged agents
		if ev.Type() == event.Create.String() || ev.Type() == event.Delete.String() {
			logCtx.WithField("type", ev.Type()).Debug("Discarding event for unmanaged agent")
			return nil
		}
	}

	eventWriter := s.eventWriters.Get(c.agentName)
	if eventWriter == nil {
		return fmt.Errorf("panic: event writer not found for agent %s", c.agentName)
	}

	logCtx = logCtx.WithFields(logrus.Fields{
		"resource_id": event.ResourceID(ev),
		"event_id":    event.EventID(ev),
	})
	logCtx.Trace("Adding an event to the event writer")
	eventWriter.Add(ev)
	logging.LogEventSent(logCtx, ev)

	return nil
}

// Subscribe implements a bi-directional stream to exchange application updates
// between the agent and the server.
//
// The connection is kept open until the agent closes it, and the stream tries
// to send updates to the agent as long as possible.
//
// Subscribe is called by GRPC machinery.
func (s *Server) Subscribe(subs eventstreamapi.EventStream_SubscribeServer) error {
	c, err := s.newClientConnection(subs.Context(), s.options.MaxStreamDuration)
	if err != nil {
		return err
	}

	if s.options.acceptCheck != nil {
		if err := s.options.acceptCheck(c.agentName); err != nil {
			c.logCtx.WithError(err).Warn("Rejecting agent connection")
			return status.Errorf(codes.Unavailable, "%s", err)
		}
	}

	target := s.observeSubscribeSendErrors(c, subs)

	// Become the agent's active client, preempt whichever client we replace,
	// and take over its event writer - all under one lock.
	// The new client is registered before the previous one is canceled, so that
	// the previous client's onDisconnect sees that it is no longer the active
	// client and leaves this connection's status alone. The previous client is
	// canceled before its target is replaced, so its event writer loop stops
	// aiming at the old stream rather than at ours.
	s.activeClientsMu.Lock()

	previous := s.activeClients[c.agentName]
	s.activeClients[c.agentName] = c

	if s.metrics != nil {
		metrics.SetAgentConnectionTime(c.agentName, c.start)
	}

	if previous != nil && previous != c {
		previous.cancelFn()
	}

	eventWriter := s.eventWriters.Get(c.agentName)
	if eventWriter != nil {
		eventWriter.UpdateTarget(target)
	} else {
		eventWriter = event.NewEventWriter(c.agentName, target, logging.GetDefaultLogger().ModuleLogger("EventWriter"))
		if s.metrics != nil {
			// set function to call when an event is discarded
			eventWriter.SetOnDiscard(func(eventType, resourceType string) {
				s.metrics.EventWriterEventsDiscarded.WithLabelValues(c.agentName, eventType, resourceType).Inc()
			})
		}
		s.eventWriters.Add(c.agentName, eventWriter)
	}
	s.activeClientsMu.Unlock()

	if previous != nil && previous != c {
		// An agent is only ever expected to hold one Subscribe stream.
		previous.logCtx.WithFields(logrus.Fields{
			"previous_client_addr": grpcutil.AddressFromContext(previous.ctx),
			"new_client_addr":      grpcutil.AddressFromContext(subs.Context()),
		}).Warn("Agent connected while a previous stream was still active, disconnecting the previous stream")
	}

	s.setConnectionStatus(c, v1alpha1.ConnectionStatusSuccessful, c.start)

	if s.metrics != nil {
		// increase counter to track how many agents are currently connected with principal
		s.metrics.AgentConnected.Inc()

		// increase counter to track how many times an agent has connected/reconnected to principal
		s.metrics.AgentConnectionCount.WithLabelValues(c.agentName).Inc()
	}

	go eventWriter.SendWaitingEvents(c.ctx)

	// Notify to run handlers for the newly connected agent.
	//
	// Neither failure below returns: by this point the client is registered,
	// the gauge is incremented and the agent is marked connected, and only the
	// teardown at the end of Subscribe undoes all three. Returning here would
	// strand the registration, so an agent that never disconnects in the
	// registry keeps the gauge high and makes every later reconnect preempt a
	// client that is already gone.
	if s.options.notifyOnConnect != nil {
		mode, err := session.ClientModeFromContext(c.ctx)
		if err != nil {
			c.logCtx.WithError(err).Error("Unable to determine agent mode, skipping connect handlers")
			c.cancelFn()
		} else {
			select {
			case <-c.ctx.Done():
			case s.options.notifyOnConnect <- types.NewAgent(c.agentName, mode):
			}
		}
	}

	// We receive events in a dedicated go routine
	go func() {
		defer s.onDisconnect(c)
		c.logCtx.Trace("Starting event receiver routine")
		for {
			select {
			case <-c.ctx.Done():
				c.logCtx.Info("Stopping event receiver routine")
				return
			default:
				err := s.recvFunc(c, subs)
				if err != nil {
					c.logCtx.Infof("Receiver disconnected: %v", err)
					c.cancelFn()
				}

				if s.metrics != nil {
					// count no of events received from agent
					s.metrics.EventReceived.Inc()
				}
			}
		}
	}()

	// We send events in a dedicated go routine
	go func() {
		defer s.onDisconnect(c)
		c.logCtx.Tracef("Starting event sender routine")
		for {
			select {
			case <-c.ctx.Done():
				c.logCtx.Info("Stopping event sender routine")
				return
			default:
				err := s.sendFunc(c, subs)
				if err != nil {
					c.logCtx.Infof("Send: %v", err)
					c.cancelFn()
				}

				if s.metrics != nil {
					// count no of events sent to agent
					s.metrics.EventSent.Inc()
				}
			}
		}
	}()

	// Block until the client context is canceled.
	<-c.ctx.Done()
	c.logCtx.Info("Closing EventStream")
	s.onDisconnect(c)

	s.activeClientsMu.Lock()
	if s.activeClients[c.agentName] == c {
		delete(s.activeClients, c.agentName)

		if s.metrics != nil {
			metrics.DeleteAgentConnectionTime(c.agentName)
		}
	}
	s.activeClientsMu.Unlock()

	if s.metrics != nil {
		// decrease counter when an agent is disconnected with principal.
		// Every Subscribe increments this once, so every Subscribe has to
		// decrement it once, preempted or not.
		s.metrics.AgentConnected.Dec()
	}

	return nil
}

// ConnectedAgentCount returns the number of currently connected agents.
func (s *Server) ConnectedAgentCount() int {
	s.activeClientsMu.Lock()
	defer s.activeClientsMu.Unlock()
	return len(s.activeClients)
}

// DisconnectAll cancels every active agent stream, forcing all agents to disconnect.
func (s *Server) DisconnectAll() {
	// statusMu is taken before activeClientsMu, the order setConnectionStatus
	// uses, and held across every write below. An agent that reconnects while
	// this runs registers in the fresh map and is genuinely connected, so its
	// Successful has to settle after these writes rather than before them.
	s.statusMu.Lock()
	defer s.statusMu.Unlock()

	s.activeClientsMu.Lock()
	clients := s.activeClients
	s.activeClients = make(map[string]*client)

	if s.metrics != nil {
		for name := range clients {
			metrics.DeleteAgentConnectionTime(name)
		}
	}
	s.activeClientsMu.Unlock()

	for name, c := range clients {
		logrus.WithField("agent", name).Info("Disconnecting agent (HA demote)")
		s.clusterMgr.SetAgentConnectionStatus(name, v1alpha1.ConnectionStatusFailed, time.Now())
		if c.cancelFn != nil {
			c.cancelFn()
		}
	}
}

// DisconnectAgent cancels the event stream for a specific agent, forcing it
// to disconnect. Returns true if the agent was connected and has been
// disconnected, false otherwise.
func (s *Server) DisconnectAgent(agentName string) bool {
	// statusMu is taken before activeClientsMu, the order setConnectionStatus
	// uses, and held across the removal and the write together. Releasing it in
	// between would let an agent that reconnects in the gap write Successful
	// first and have this Failed land on top of a live connection.
	s.statusMu.Lock()
	defer s.statusMu.Unlock()

	s.activeClientsMu.Lock()
	c, found := s.activeClients[agentName]
	if !found || c == nil {
		s.activeClientsMu.Unlock()
		return false
	}
	delete(s.activeClients, agentName)

	if s.metrics != nil {
		metrics.DeleteAgentConnectionTime(agentName)
	}
	s.activeClientsMu.Unlock()

	s.clusterMgr.SetAgentConnectionStatus(agentName, v1alpha1.ConnectionStatusFailed, time.Now())

	if c.cancelFn != nil {
		c.cancelFn()
	}
	return true
}

// Push implements a client-side stream to receive updates for the client's
// Application resources.
// Push is called by GRPC machinery.
func (s *Server) Push(pushs eventstreamapi.EventStream_PushServer) error {
	logCtx := s.log().WithField("method", "Push")

	var ctx context.Context
	var cancel context.CancelFunc
	if s.options.MaxStreamDuration > 0 {
		logCtx.Debugf("Setting timeout to %v", s.options.MaxStreamDuration)
		ctx, cancel = context.WithTimeout(pushs.Context(), s.options.MaxStreamDuration)
	} else {
		ctx, cancel = context.WithCancel(pushs.Context())
	}
	defer cancel()

	agentName, err := session.ClientIDFromContext(ctx)
	if err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}

	logCtx = logCtx.WithField("client", agentName)
	logCtx.Debug("A new client connected to the event stream")

	summary := &eventstreamapi.PushSummary{}

recvloop:
	for {
		u, err := pushs.Recv()
		if err != nil {
			st, ok := status.FromError(err)
			if ok {
				logCtx.Errorf("Error receiving event: %s", st.String())
			} else if err == io.EOF {
				logCtx.Infof("Client disconnected from stream")
			} else {
				logCtx.WithError(err).Errorf("Unexpected error")
			}
			break recvloop
		}
		select {
		case <-ctx.Done():
			logCtx.Infof("Context canceled")
			break recvloop
		default:
			// In the Push stream, only application updates will be processed.
			// However, depending on configuration, an application update that
			// is observed may result in the creation of this particular app
			// in the server's application backend.
			ev, err := format.FromProto(u.Event)
			if err != nil {
				logCtx.Errorf("Could not deserialize event from wire: %v", err)
				continue
			}
			app := &v1alpha1.Application{}
			err = ev.DataAs(app)
			if err != nil {
				logCtx.Errorf("Could not deserialize application from event: %v", err)
				continue
			}
			logCtx.Infof("Received update for: %s", app.QualifiedName())
			s.queues.RecvQ(agentName).Add(ev)
			summary.Received += 1
		}
	}

	logCtx.Infof("Sending summary to agent")
	err = pushs.SendAndClose(summary)
	if err != nil {
		logCtx.Errorf("Error sending summary: %v", err)
	}

	return nil
}

// IsAgentConnected returns true if the agent is connected to the server via the event stream.
func (s *Server) IsAgentConnected(agentName string) bool {
	s.activeClientsMu.Lock()
	defer s.activeClientsMu.Unlock()
	_, found := s.activeClients[agentName]
	return found
}

// MarkConnected registers agentName as an active client.
func (s *Server) MarkConnected(agentName string) {
	s.activeClientsMu.Lock()
	defer s.activeClientsMu.Unlock()
	s.activeClients[agentName] = &client{agentName: agentName}
}

// MarkDisconnected removes agentName from active clients.
func (s *Server) MarkDisconnected(agentName string) {
	s.activeClientsMu.Lock()
	defer s.activeClientsMu.Unlock()
	delete(s.activeClients, agentName)
}

func (s *Server) log() *logrus.Entry {
	return logging.SelectLogger(s.options.logger).ModuleLogger("grpc.AppStream")
}
