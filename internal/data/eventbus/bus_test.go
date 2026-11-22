package eventbus

import (
	"context"
	"errors"
	"testing"
	"time"

	go_event "github.com/jninng/go_event"

	"grape/internal/biz"
)

// 事件契约单测：载荷编解码与消费分派的对称性（发布侧显式编码、消费侧由
// 库的缺省 JSON Codec 解码）、合并键与请求消息的事实装配。事务内追加与
// 认领往返由 pg_sqlc 集成测试覆盖（GRAPE_TEST_DSN 门控）。

// recordHandler 是消费 handler 替身：记录最近一次领域消息。
type recordHandler struct {
	fn func(biz.DocumentIndexRequest) error
}

func (h recordHandler) HandleDocumentIndex(_ context.Context, req biz.DocumentIndexRequest) error {
	return h.fn(req)
}

// Test_encodePayload_decodes_with_default_codec 验证发布侧编码可被事件库
// 缺省 JSON Codec 原样解码（两侧 encoding/json 同语义）。
func Test_encodePayload_decodes_with_default_codec(t *testing.T) {
	payload, err := encodePayload(documentIndexPayload{TenantID: "t-1", UserID: 3, DocumentID: 9})
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	var decoded documentIndexPayload
	if err := go_event.NewJSONCodec().Decode(payload, &decoded); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if decoded != (documentIndexPayload{TenantID: "t-1", UserID: 3, DocumentID: 9}) {
		t.Fatalf("decoded = %+v, want original payload", decoded)
	}
}

// Test_handleDocumentIndex_folds_envelope_to_request 验证信封折叠：事件 ID
// 与发生时刻进入领域消息（消费侧幂等 CAS 的事实来源），payload 承载身份
// 与条目，handler 错误原样上抛。
func Test_handleDocumentIndex_folds_envelope_to_request(t *testing.T) {
	var got biz.DocumentIndexRequest
	bus := &Bus{}
	handler := bus.handleDocumentIndex(recordHandler{fn: func(req biz.DocumentIndexRequest) error {
		got = req
		return nil
	}})
	occurred := time.Now().UTC().Truncate(time.Second)
	err := handler(context.Background(), go_event.Envelope[documentIndexPayload]{
		ID:         "evt-1",
		Type:       documentIndexEventName,
		Payload:    documentIndexPayload{TenantID: "t-1", UserID: 3, DocumentID: 9},
		OccurredAt: occurred,
	})
	if err != nil {
		t.Fatalf("handler: %v", err)
	}
	if got.EventID != "evt-1" || got.TenantID != "t-1" || got.UserID != 3 || got.DocumentID != 9 || !got.RequestedAt.Equal(occurred) {
		t.Fatalf("request = %+v, want envelope facts folded in", got)
	}

	wantErr := errors.New("boom")
	failing := bus.handleDocumentIndex(recordHandler{fn: func(biz.DocumentIndexRequest) error { return wantErr }})
	if err := failing(context.Background(), go_event.Envelope[documentIndexPayload]{}); !errors.Is(err, wantErr) {
		t.Fatalf("handler error = %v, want original", err)
	}
}

// Test_documentIndexCoalesceKey 验证合并键按租户与条目作用域。
func Test_documentIndexCoalesceKey(t *testing.T) {
	if got := documentIndexCoalesceKey("t-1", 9); got != "kb_index:t-1:9" {
		t.Fatalf("coalesce key = %q, want kb_index:t-1:9", got)
	}
}

// instanceRecordHandler 是启动事件消费 handler 替身：记录最近一次领域消息。
type instanceRecordHandler struct {
	fn func(biz.InstanceStarted) error
}

func (h instanceRecordHandler) HandleInstanceStarted(_ context.Context, started biz.InstanceStarted) error {
	return h.fn(started)
}

// Test_handleInstanceStarted_folds_envelope_to_message 验证启动事件信封
// 折叠：事件 ID 与发生时刻随消息透出，payload 承载实例身份与启动时刻，
// handler 错误原样上抛。
func Test_handleInstanceStarted_folds_envelope_to_message(t *testing.T) {
	var got biz.InstanceStarted
	bus := &Bus{}
	handler := bus.handleInstanceStarted(instanceRecordHandler{fn: func(started biz.InstanceStarted) error {
		got = started
		return nil
	}})
	occurred := time.Now().UTC().Truncate(time.Second)
	startedAt := occurred.Add(-time.Minute)
	err := handler(context.Background(), go_event.Envelope[instanceStartedPayload]{
		ID:         "evt-2",
		Type:       instanceStartedEventName,
		Payload:    instanceStartedPayload{InstanceID: "10.0.0.5-12345", AppID: "node-1", StartedAt: startedAt},
		OccurredAt: occurred,
	})
	if err != nil {
		t.Fatalf("handler: %v", err)
	}
	if got.EventID != "evt-2" || got.InstanceID != "10.0.0.5-12345" || got.AppID != "node-1" || !got.StartedAt.Equal(startedAt) || !got.OccurredAt.Equal(occurred) {
		t.Fatalf("started = %+v, want envelope facts folded in", got)
	}

	wantErr := errors.New("boom")
	failing := bus.handleInstanceStarted(instanceRecordHandler{fn: func(biz.InstanceStarted) error { return wantErr }})
	if err := failing(context.Background(), go_event.Envelope[instanceStartedPayload]{}); !errors.Is(err, wantErr) {
		t.Fatalf("handler error = %v, want original", err)
	}
}

// Test_newEventID_unique 验证事件 ID 随机生成且不重复（合并投递要求每次
// 发布新 ID）。
func Test_newEventID_unique(t *testing.T) {
	seen := map[string]struct{}{}
	for range 64 {
		id, err := newEventID()
		if err != nil {
			t.Fatalf("newEventID: %v", err)
		}
		if _, dup := seen[id]; dup {
			t.Fatalf("duplicate event id %q", id)
		}
		seen[id] = struct{}{}
	}
	if documentIndexEventName == "" || documentIndexConsumer == "" {
		t.Fatalf("event name and consumer identity must be non-empty constants")
	}
}
