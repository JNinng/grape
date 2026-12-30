package agent

// toolTiers（gateway.go）直测：分级静态表全量钉值——既有四件与子 agent
// 任务六件，分级错了会静默放宽或多弹确认，必须逐项断言。

import (
	"testing"

	"github.com/jninng/trpc_agent_go_ack"
	"grape/internal/agent/tools"
)

func TestToolTiers_declaredTools_pinExpectedTiers(t *testing.T) {
	want := map[string]ack.Tier{
		tools.EchoToolName:             ack.TierAllow,
		tools.GetCurrentUserToolName:   ack.TierAllow,
		tools.FindUsersByNameToolName:  ack.TierAllow,
		tools.UpdateMyNicknameToolName: ack.TierConfirm,
		taskRunToolStart:               ack.TierConfirm,
		taskRunToolCancel:              ack.TierConfirm,
		taskRunToolList:                ack.TierAllow,
		taskRunToolGet:                 ack.TierAllow,
		taskRunToolTranscript:          ack.TierAllow,
		taskRunToolWait:                ack.TierAllow,
	}
	got := toolTiers()
	if len(got) != len(want) {
		t.Fatalf("tier table size = %d, want %d", len(got), len(want))
	}
	for name, tier := range want {
		if got[name] != tier {
			t.Fatalf("tier of %s = %v, want %v", name, got[name], tier)
		}
	}
}
