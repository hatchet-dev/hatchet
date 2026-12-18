package streams

import (
	"context"
	"errors"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	contracts "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
	v1 "github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

// ServiceV2 serves the service from the v2 engine: an engine configured for v2 registers it in
// place of ServiceImpl, and the methods it does not override are v1's.
type ServiceV2 struct {
	*ServiceImpl
}

// WithV2 returns the service the v2 engine registers in place of svc.
func WithV2(svc Service) Service {
	return &ServiceV2{svc.(*ServiceImpl)}
}

const (
	// streamReadPage is how many messages one read of a subscription takes
	streamReadPage = 100
	// streamPollInterval is how often a caught-up subscription looks for new messages
	streamPollInterval = 100 * time.Millisecond
)

// entitledV2 checks the tenant's entitlement and the stream's address, as v1 does.
func (s *ServiceImpl) entitledV2(ctx context.Context, tenant *sqlcv1.Tenant, namespace, topic string) error {
	entitled, err := s.repo.TenantEntitlement().HasEntitlement(ctx, tenant.ID, v1.EntitlementDurableStreams)

	if err != nil {
		return err
	}

	if !entitled {
		return connect.NewError(connect.CodePermissionDenied, errNotEntitled)
	}

	if err := v1.ValidateStreamAddress(namespace, topic); err != nil {
		return connect.NewError(connect.CodeInvalidArgument, err)
	}

	return nil
}

func (s *ServiceImpl) publishV2(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.PublishStreamMessageRequest) (*contracts.PublishStreamMessageResponse, error) {
	entries := []*contracts.StreamPublishEntry{{Payload: req.Payload, PayloadRef: req.PayloadRef}}

	if err := s.publishEntriesV2(ctx, tenant, req.Namespace, req.Topic, req.ProducerId, req.ProducerSeq, entries); err != nil {
		return nil, err
	}

	return &contracts.PublishStreamMessageResponse{}, nil
}

func (s *ServiceImpl) publishBatchV2(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.PublishStreamMessagesRequest) (*contracts.PublishStreamMessagesResponse, error) {
	if err := s.publishEntriesV2(ctx, tenant, req.Namespace, req.Topic, req.ProducerId, req.FirstProducerSeq, req.Entries); err != nil {
		return nil, err
	}

	return &contracts.PublishStreamMessagesResponse{}, nil
}

func (s *ServiceImpl) publishEntriesV2(ctx context.Context, tenant *sqlcv1.Tenant, namespace, topic, producerID string, firstSeq int64, entries []*contracts.StreamPublishEntry) error {
	if err := s.entitledV2(ctx, tenant, namespace, topic); err != nil {
		return err
	}

	if producerID == "" {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("producer_id is required"))
	}

	if firstSeq < 0 {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("producer sequence must not be negative"))
	}

	pub := repov2.StreamPublish{StreamAddress: repov2.StreamAddress{Namespace: namespace, Topic: topic}, ProducerID: producerID, FirstSeq: firstSeq}

	for i, e := range entries {
		// a ref is checked against the uploads, which v2 shares with v1; its size is the upload's
		ref, size, err := s.validatePublishEntry(ctx, tenant.ID, e)

		if err != nil {
			if len(entries) > 1 {
				return wrapEntryError(i, err)
			}

			return err
		}

		body := repov2.StreamMessageBody{Payload: e.Payload, PayloadRef: e.PayloadRef}

		if ref != nil {
			body.RefSize = size
		}

		pub.Messages = append(pub.Messages, body)
	}

	stored, err := s.repov2.Views().PublishStream(ctx, tenant.ID, pub)

	var gap *repov2.StreamGapError

	if errors.As(err, &gap) {
		return connect.NewError(connect.CodeFailedPrecondition, gap)
	}

	if err != nil {
		s.l.Error().Err(err).Msg("v2 streams: could not publish")
		return connect.NewError(connect.CodeUnavailable, errors.New("could not persist stream message"))
	}

	// the stored payload bytes, into the v2 stream bytes aggregate at the next flush
	s.usageV2.AddStreamPublished(tenant.ID, stored)

	return nil
}

// subscribeV2 sends the stream's messages after the cursor, or from where readers without one
// start, then polls for new ones until the client leaves. A stream not published to yet is waited
// for.
func (s *ServiceImpl) subscribeV2(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.SubscribeStreamRequest, send func(*contracts.StreamMessage) error) error {
	if err := s.entitledV2(ctx, tenant, req.Namespace, req.Topic); err != nil {
		return err
	}

	addr := repov2.StreamAddress{Namespace: req.Namespace, Topic: req.Topic}

	var cursor *repov2.StreamCursor

	if req.Cursor != nil && *req.Cursor != "" {
		parsed, err := repov2.ParseStreamCursor(*req.Cursor)

		if err != nil {
			return connect.NewError(connect.CodeInvalidArgument, err)
		}

		cursor = &parsed
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	deregister := s.streamSessions.Register(cancel)
	defer deregister()

	ticker := time.NewTicker(streamPollInterval)
	defer ticker.Stop()

	for {
		sent, err := s.sendPageV2(ctx, tenant, addr, &cursor, send)

		if err != nil {
			return err
		}

		// a full page has more behind it
		if sent == streamReadPage {
			continue
		}

		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// sendPageV2 sends the next page of the stream's messages after the cursor, and moves it on.
func (s *ServiceImpl) sendPageV2(ctx context.Context, tenant *sqlcv1.Tenant, addr repov2.StreamAddress, cursor **repov2.StreamCursor, send func(*contracts.StreamMessage) error) (int, error) {
	st, err := s.repov2.Views().GetStream(ctx, tenant.ID, addr)

	if errors.Is(err, repov2.ErrStreamNotFound) {
		return 0, nil
	}

	if err != nil {
		return 0, err
	}

	after := st.Start

	if *cursor != nil {
		after = **cursor
	}

	entries, err := s.repov2.Views().ReadStream(ctx, tenant.ID, st, after, streamReadPage)

	if err != nil || len(entries) == 0 {
		return 0, err
	}

	msg := &contracts.StreamMessage{Entries: make([]*contracts.StreamEntry, len(entries))}

	// the inline payload bytes sent, into the v2 stream bytes aggregate at the next flush (a payload
	// fetched by reference is counted where it is fetched)
	var delivered int64

	for i, e := range entries {
		msg.Entries[i] = &contracts.StreamEntry{Payload: e.Payload, PayloadRef: e.PayloadRef, Cursor: e.Cursor.String(), CreatedAt: timestamppb.New(e.CreatedAt)}
		delivered += int64(len(e.Payload))
	}

	last := entries[len(entries)-1].Cursor
	msg.Cursor = last.String()

	if err := send(msg); err != nil {
		return 0, err
	}

	s.usageV2.AddStreamDelivered(tenant.ID, delivered)
	*cursor = &last

	return len(entries), nil
}

func (s *ServiceImpl) resetV2(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.ResetStreamTopicRequest) (*contracts.ResetStreamTopicResponse, error) {
	if err := s.entitledV2(ctx, tenant, req.Namespace, req.Topic); err != nil {
		return nil, err
	}

	var at *repov2.StreamCursor

	if req.Cursor != nil && *req.Cursor != "" {
		parsed, err := repov2.ParseStreamCursor(*req.Cursor)

		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}

		at = &parsed
	}

	if err := s.repov2.Views().ResetStream(ctx, tenant.ID, repov2.StreamAddress{Namespace: req.Namespace, Topic: req.Topic}, at); err != nil {
		return nil, err
	}

	return &contracts.ResetStreamTopicResponse{}, nil
}

func (s *ServiceImpl) getTopicMetadataV2(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.GetStreamTopicMetadataRequest) (*contracts.StreamTopicMetadata, error) {
	if err := s.entitledV2(ctx, tenant, req.Namespace, req.Topic); err != nil {
		return nil, err
	}

	st, err := s.repov2.Views().GetStream(ctx, tenant.ID, repov2.StreamAddress{Namespace: req.Namespace, Topic: req.Topic})

	if errors.Is(err, repov2.ErrStreamNotFound) {
		return nil, connect.NewError(connect.CodeNotFound, err)
	}

	if err != nil {
		return nil, err
	}

	md := &contracts.StreamTopicMetadata{Namespace: req.Namespace, Topic: req.Topic, TenantId: tenant.ID.String(), MessageCount: st.LastOffset}

	if st.LastOffset > 0 {
		latest := repov2.StreamCursor{Offset: st.LastOffset, EventID: st.LastEventID}.String()
		md.LatestCursor = &latest
		md.LastPublishedAt = timestamppb.New(st.LastPublishedAt)
	}

	return md, nil
}

func (s *ServiceV2) Publish(ctx context.Context, req *contracts.PublishStreamMessageRequest) (*contracts.PublishStreamMessageResponse, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)

	return s.publishV2(ctx, tenant, req)
}

func (s *ServiceV2) PublishBatch(ctx context.Context, req *contracts.PublishStreamMessagesRequest) (*contracts.PublishStreamMessagesResponse, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)

	return s.publishBatchV2(ctx, tenant, req)
}

func (s *ServiceV2) Subscribe(ctx context.Context, req *contracts.SubscribeStreamRequest, connectStream *connect.ServerStream[contracts.StreamMessage]) error {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)

	return s.subscribeV2(ctx, tenant, req, connectStream.Send)
}

func (s *ServiceV2) Reset(ctx context.Context, req *contracts.ResetStreamTopicRequest) (*contracts.ResetStreamTopicResponse, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)

	return s.resetV2(ctx, tenant, req)
}

func (s *ServiceV2) GetTopicMetadata(ctx context.Context, req *contracts.GetStreamTopicMetadataRequest) (*contracts.StreamTopicMetadata, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)

	return s.getTopicMetadataV2(ctx, tenant, req)
}
