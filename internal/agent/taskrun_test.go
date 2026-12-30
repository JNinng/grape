package agent

// taskrun.go 常量契约直测：把与框架与前端约定的字面值钉住（工具名以框架
// tool/taskrun 的实际字符串为基准），唤醒消息模板逐字断言，血缘 ctx 往返。

import (
	"context"
	"testing"
)

func TestTaskRunContract_toolNamesMatchFrameworkConstants(t *testing.T) {
	// 框架 tool/taskrun/tool.go 的 toolSpawn/List/Get/Cancel/Wait/Transcript。
	want := [6]string{
		"start_task_run",
		"list_task_runs",
		"get_task_run",
		"cancel_task_run",
		"wait_task_run",
		"read_task_run_transcript",
	}
	got := [6]string{taskRunToolStart, taskRunToolList, taskRunToolGet, taskRunToolCancel, taskRunToolWait, taskRunToolTranscript}
	if got != want {
		t.Fatalf("task run tool names = %v, want %v", got, want)
	}
}

func TestTaskRunContract_metadataEventAndMessageKeys(t *testing.T) {
	if taskRunMetadataBranchKey != "branch_key" {
		t.Fatalf("branch key metadata name = %q, want branch_key", taskRunMetadataBranchKey)
	}
	if taskRunMetadataRedispatchedFrom != "redispatched_from" {
		t.Fatalf("redispatched-from metadata name = %q, want redispatched_from", taskRunMetadataRedispatchedFrom)
	}
	if taskRunMetadataTimeoutSeconds != "timeout_seconds" {
		t.Fatalf("timeout-seconds metadata name = %q, want timeout_seconds", taskRunMetadataTimeoutSeconds)
	}
	if taskRunEventName != "task_run_result" {
		t.Fatalf("card event name = %q, want task_run_result", taskRunEventName)
	}
	if taskRunEventOrigin != "taskrun" {
		t.Fatalf("card event origin = %q, want taskrun", taskRunEventOrigin)
	}
	if taskRunWakeRunIDPrefix != "taskresult-" {
		t.Fatalf("wake run id prefix = %q, want taskresult-", taskRunWakeRunIDPrefix)
	}
	if taskRunForwardedProp != "taskrun" {
		t.Fatalf("forwarded props key = %q, want taskrun", taskRunForwardedProp)
	}
	if messageNameUser != "user" || messageNameTaskRun != "taskrun" {
		t.Fatalf("message names = (%q, %q), want (user, taskrun)", messageNameUser, messageNameTaskRun)
	}
}

func TestTaskRunWakeMessage_completedTask_rendersOneLineTemplate(t *testing.T) {
	card := TaskRunCard{
		Origin:         taskRunEventOrigin,
		TaskID:         "run-9",
		RunID:          "wake-1",
		ChildSessionID: "taskrun:run-9:1700000000",
		Status:         "completed",
		Summary:        "imported 12 rows",
	}
	want := "[taskrun] Background task run-9 finished: completed. " +
		"Summary: imported 12 rows. Child session taskrun:run-9:1700000000; " +
		"use read_task_run_transcript for details."
	if got := taskRunWakeMessage(card); got != want {
		t.Fatalf("wake message = %q, want %q", got, want)
	}
}

func TestTaskRunWakeMessage_failedTaskWithEmptySummary_rendersPlaceholders(t *testing.T) {
	// 失败任务 Summary 为空（框架取 Error 为 Summary，但空值不做特殊处理）：
	// 模板占位原样留空，不省略分隔符。
	card := TaskRunCard{TaskID: "run-1", ChildSessionID: "child-1", Status: "failed"}
	want := "[taskrun] Background task run-1 finished: failed. " +
		"Summary: . Child session child-1; use read_task_run_transcript for details."
	if got := taskRunWakeMessage(card); got != want {
		t.Fatalf("wake message with empty summary = %q, want %q", got, want)
	}
}

func TestTaskRunLineage_roundTripsThroughContext(t *testing.T) {
	ctx := withTaskRunLineage(context.Background(), "run-7")
	if got := taskRunLineageFromContext(ctx); got != "run-7" {
		t.Fatalf("lineage from ctx = %q, want run-7", got)
	}
	if got := taskRunLineageFromContext(context.Background()); got != "" {
		t.Fatalf("lineage from plain ctx = %q, want empty", got)
	}
}
