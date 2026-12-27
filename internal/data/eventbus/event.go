package eventbus

import (
	"encoding/json"
	"fmt"
	"time"

	go_event "github.com/jninng/go_event"

	"github.com/jackc/pgx/v5"
)

// 知识条目索引请求事件契约。事件名是认领与路由的稳定标识（改名即破坏性
// 变更——存量事件行的 type 不可回溯），消费者身份是认领键（新增/改名 =
// 新消费者从头重放保留窗口内的历史）。
const (
	// documentIndexEventName 是知识条目索引请求事件名。
	documentIndexEventName = "kb_document.index_requested"
	// documentIndexConsumer 是索引请求的消费者身份（event_claim 的
	// consumer_type）。
	documentIndexConsumer = "grape-knowledge-indexer"
)

// documentIndexPayload 是索引请求事件的 JSON 载荷：操作者身份（消费侧
// 重建租户事务与审计操作者）与目标条目。
type documentIndexPayload struct {
	TenantID   string `json:"tenant_id"`
	UserID     int64  `json:"user_id"`
	DocumentID int64  `json:"document_id"`
}

// documentIndexCoalesceKey 构造合并投递键（同 (Type, CoalesceKey) 作用域
// 内最新一次发布取代待消费前驱）：键 = 租户 + 条目，全局唯一。注意键
// 作用域与条目 ID 正交于事件 ID——同键并发发布不互斥，幂等由消费侧
// EventID CAS 承担。
func documentIndexCoalesceKey(tenantID string, documentID int64) string {
	return fmt.Sprintf("kb_index:%s:%d", tenantID, documentID)
}

// encodePayload 编码事件载荷（go_event 缺省 JSON Codec 的编码形态一致：
// 发布侧显式编码、消费侧由库的 Codec 解码，两侧同为 encoding/json 语义）。
func encodePayload(p documentIndexPayload) ([]byte, error) {
	payload, err := json.Marshal(p)
	if err != nil {
		return nil, fmt.Errorf("eventbus: encode document index payload: %w", err)
	}
	return payload, nil
}

// —— 进程启动事件——
// 与索引事件的差异面：直接发布（库的强类型 Publish，事件 ID / 编码 / 就近
// 唤醒全由库承办）且不设合并键（每次启动都是独立事实）；广播与认领两种
// 消费模式各挂一订阅。

// instanceStartedEventName 是进程启动事件名。
const instanceStartedEventName = "runtime.instance_started"

// instanceStartedConsumer 是启动事件认领订阅的消费者身份。认领订阅必须
// 显式自带身份：Runner 缺省身份是索引消费者的，混用会共享认领状态与重试
// 水位。
const instanceStartedConsumer = "grape-instance-watcher"

// instanceStartedEvent 启动事件声明值：包级声明，发布与两路订阅共用同一
// 值，事件名不散落（事件库推荐形态）。
var instanceStartedEvent = go_event.Declare[instanceStartedPayload](instanceStartedEventName)

// instanceStartedPayload 是进程启动事件的 JSON 载荷：实例身份（IP-PID 与
// 应用 ID）与启动时刻。
type instanceStartedPayload struct {
	InstanceID string    `json:"instance_id"`
	AppID      string    `json:"app_id"`
	StartedAt  time.Time `json:"started_at"`
}

// pgxTx 显式命名调用方业务事务类型（与 pgxc.TransactionalAppender.AppendTx
// 的入参一致）：outbox 追加加入业务事务，提交/回滚归调用方。
type pgxTx = pgx.Tx
