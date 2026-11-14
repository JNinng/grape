// Package toolstate 是工具箱用户级启停状态键与取值编码的单一契约点：键
// 名 `tool:<name>:enabled`（避开框架保留前缀 app:/user:/temp:）、取值
// "true"/"false" 字节串，存 agent_user_states。骨架根包（权限过滤器）与
// httpapi（启停端点）共用本包，避免两端各自拼键造成漂移。会话级覆盖不
// 落库（forwardedProps per-run 机制，见根包 toolbox.go）。解析只识别这
// 两个取值，其余按缺失处理（回落缺省启用）。
package toolstate

// 键名与取值的字面契约：改名或换编码必须两侧同批提交，且用户状态中的
// 存量键按缺失处理（回落缺省启用）。
const (
	keyPrefix  = "tool:"
	keySuffix  = ":enabled"
	valueTrue  = "true"
	valueFalse = "false"
)

// Key 返回工具箱用户级启停的状态键。
func Key(name string) string { return keyPrefix + name + keySuffix }

// Value 是启停布尔值的持久化字节串。
func Value(enabled bool) []byte {
	if enabled {
		return []byte(valueTrue)
	}
	return []byte(valueFalse)
}

// Parse 解析持久化值：返回 (启用值, 是否命中)。仅识别 true/false，
// 其余（含空值）按缺失处理。
func Parse(raw []byte) (enabled bool, ok bool) {
	switch string(raw) {
	case valueTrue:
		return true, true
	case valueFalse:
		return false, true
	}
	return false, false
}
