package agent

// runRegistry（taskrun_registry.go）直测：登记/注销/查询的键隔离与句柄
// 比对、emit 的不在途语义（未登记与运行已结束同形 ErrRunNotInFlight）、
// 卡片载荷的多种到达形态解析与事件构造。真实框架 runner 下的 hook 生命
// 周期见 taskrun_registry_e2e_test.go。

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	aguievents "github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/events"
	"trpc.group/trpc-go/trpc-agent-go/server/agui/adapter"
	aguirunner "trpc.group/trpc-go/trpc-agent-go/server/agui/runner"
)

// deadRun 是包外可构造的最小 *aguirunner.Run（零值句柄）：Input() 为 nil、
// Emit 恒返回框架的「运行已结束」错误——正好覆盖两个旁路形态。
func deadRun() *aguirunner.Run { return &aguirunner.Run{} }

func TestRunRegistryPut_thenGetHitsOnlySameKey(t *testing.T) {
	reg := newRunRegistry(nil)
	run := deadRun()
	reg.put("t-1:7", "th-1", run)

	got, ok := reg.get("t-1:7", "th-1")
	if !ok || got != run {
		t.Fatalf("get = (%v, %v), want the registered run", got, ok)
	}
	if _, ok := reg.get("t-1:7", "th-2"); ok {
		t.Fatal("get with another thread hit, want a miss")
	}
	if _, ok := reg.get("t-2:7", "th-1"); ok {
		t.Fatal("get with another user hit, want a miss")
	}
}

func TestRunRegistryRemove_staleHandleDoesNotEvictNewRun(t *testing.T) {
	// 框架 unregister 先于 hook goroutine 的注销调度：旧句柄的 remove 不
	// 得清掉同键已被新一轮覆盖的登记。
	reg := newRunRegistry(nil)
	old, current := deadRun(), deadRun()
	reg.put("t-1:7", "th-1", old)
	reg.put("t-1:7", "th-1", current)

	reg.remove("t-1:7", "th-1", old)
	if _, ok := reg.get("t-1:7", "th-1"); !ok {
		t.Fatal("stale handle remove evicted the newer registration")
	}
	reg.remove("t-1:7", "th-1", current)
	if _, ok := reg.get("t-1:7", "th-1"); ok {
		t.Fatal("current handle remove left the entry registered")
	}
}

func TestRunRegistryEmit_unregistered_returnsNotInFlight(t *testing.T) {
	reg := newRunRegistry(nil)

	err := reg.emit(context.Background(), "t-1:7", "th-1", taskRunCardEvent(TaskRunCard{TaskID: "a"}))
	if !errors.Is(err, ErrRunNotInFlight) {
		t.Fatalf("emit without registration = %v, want ErrRunNotInFlight", err)
	}
}

func TestRunRegistryEmit_registeredButClosed_returnsNotInFlight(t *testing.T) {
	// 已登记但运行已结束（零值句柄 Emit 恒返回框架 errRunClosed）：视同
	// 不在途，与未登记同形。
	reg := newRunRegistry(nil)
	reg.put("t-1:7", "th-1", deadRun())

	err := reg.emit(context.Background(), "t-1:7", "th-1", taskRunCardEvent(TaskRunCard{TaskID: "a"}))
	if !errors.Is(err, ErrRunNotInFlight) {
		t.Fatalf("emit on closed run = %v, want ErrRunNotInFlight", err)
	}
}

func TestTrackHook_missingInputAndIdentity_registersNothing(t *testing.T) {
	// 零值句柄（Input 为 nil）与无身份 ctx：hook 直接返回 nil、不登记。
	reg := newRunRegistry(nil)
	hook := reg.trackHook()

	if err := hook(context.Background(), nil); err != nil {
		t.Fatalf("hook with nil run = %v, want nil", err)
	}
	if err := hook(context.Background(), deadRun()); err != nil {
		t.Fatalf("hook without input = %v, want nil", err)
	}
	if _, ok := reg.get("t-1:7", "th-1"); ok {
		t.Fatal("hook registered a run without input or identity")
	}
}

func TestTaskRunCardsFromProps_shapes(t *testing.T) {
	card := TaskRunCard{Origin: "taskrun", TaskID: "a", RunID: "w", ChildSessionID: "c", Status: "completed", Summary: "s"}

	t.Run("decodedSlice", func(t *testing.T) {
		cards, err := taskRunCardsFromProps([]TaskRunCard{card})
		if err != nil || !reflect.DeepEqual(cards, []TaskRunCard{card}) {
			t.Fatalf("cards = (%v, %v), want the slice as-is", cards, err)
		}
	})
	t.Run("jsonString", func(t *testing.T) {
		data, _ := json.Marshal([]TaskRunCard{card})
		cards, err := taskRunCardsFromProps(string(data))
		if err != nil || len(cards) != 1 || cards[0] != card {
			t.Fatalf("cards = (%v, %v), want one decoded card", cards, err)
		}
	})
	t.Run("rawMessage", func(t *testing.T) {
		data, _ := json.Marshal([]TaskRunCard{card})
		cards, err := taskRunCardsFromProps(json.RawMessage(data))
		if err != nil || len(cards) != 1 || cards[0] != card {
			t.Fatalf("cards = (%v, %v), want one decoded card", cards, err)
		}
	})
	t.Run("decodedArrayOfMaps", func(t *testing.T) {
		// 框架 JSON 解码形态：[]any of map[string]any。
		raw := []any{map[string]any{
			"origin": "taskrun", "taskId": "a", "runId": "w",
			"childSessionId": "c", "status": "completed", "summary": "s",
		}}
		cards, err := taskRunCardsFromProps(raw)
		if err != nil || !reflect.DeepEqual(cards, []TaskRunCard{card}) {
			t.Fatalf("cards = (%v, %v), want the decoded card", cards, err)
		}
	})
	t.Run("missingKey", func(t *testing.T) {
		cards, err := taskRunCardsFromProps(nil)
		if cards != nil || err != nil {
			t.Fatalf("cards = (%v, %v), want no payload without error", cards, err)
		}
	})
	t.Run("emptyArray", func(t *testing.T) {
		cards, err := taskRunCardsFromProps([]TaskRunCard{})
		if len(cards) != 0 || err != nil {
			t.Fatalf("cards = (%v, %v), want empty without error", cards, err)
		}
	})
	t.Run("invalidJSON", func(t *testing.T) {
		if _, err := taskRunCardsFromProps("not-json"); err == nil {
			t.Fatal("invalid JSON payload accepted, want a parse error")
		}
		if _, err := taskRunCardsFromProps(`{"taskId":"a"}`); err == nil {
			t.Fatal("object payload accepted, want an array shape error")
		}
	})
}

func TestTaskRunCardsFromInput_withoutProps_returnsNothing(t *testing.T) {
	if cards, err := taskRunCardsFromInput(nil); cards != nil || err != nil {
		t.Fatalf("nil input = (%v, %v), want nothing", cards, err)
	}
	cards, err := taskRunCardsFromInput(&adapter.RunAgentInput{ThreadID: "th-1"})
	if cards != nil || err != nil {
		t.Fatalf("input without forwardedProps = (%v, %v), want nothing", cards, err)
	}
}

func TestTaskRunCardEvent_nameAndValue(t *testing.T) {
	card := TaskRunCard{Origin: taskRunEventOrigin, TaskID: "a", Status: "completed"}
	evt, ok := taskRunCardEvent(card).(*aguievents.CustomEvent)
	if !ok {
		t.Fatalf("card event type = %T, want *aguievents.CustomEvent", taskRunCardEvent(card))
	}
	if evt.Name != taskRunEventName {
		t.Fatalf("event name = %q, want %q", evt.Name, taskRunEventName)
	}
	if value, ok := evt.Value.(TaskRunCard); !ok || value != card {
		t.Fatalf("event value = %#v, want the card %#v", evt.Value, card)
	}
	if err := evt.Validate(); err != nil {
		t.Fatalf("event validation: %v", err)
	}
}
