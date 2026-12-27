// Package utc 把进程本地时区固定为 UTC，经空导入触发。
//
// 全库无时区 timestamp 列承载 UTC 墙钟（口径见 internal/data/README.md
// 「时间口径」）：数据库会话时区由 deploy.ForceSessionUTC 与角色级默认
// （role.sql）统一，而 trpc-agent-go 的 session/postgres 自建池在 Go 侧
// 直接写 time.Now()——pgx 把 time.Time 绑定到无时区列时丢弃时区、按值
// 自身墙钟编码，只有进程本地时区也是 UTC，SQL 侧 CURRENT_TIMESTAMP 与
// Go 侧写入才同口径。init 先于导入方的包级变量初始化执行，启动时刻等
// 包级时间值同样落 UTC。
package utc

import "time"

func init() {
	time.Local = time.UTC
}
