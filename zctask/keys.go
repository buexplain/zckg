package zctask

// taskFieldSuffixes 是固定的 9 个 HASH 字段后缀（见 docs/maintainers.md「Redis 数据模型」），顺序与 Lua 脚本内的 FIELDS 一致。
// 所有脚本的 HDEL 都按这 9 项拼 <id>:<field> 一次传入，禁止 HKEYS/HSCAN 全表过滤。
var taskFieldSuffixes = []string{
	"type",
	"payload",
	"attempts",
	"max_attempts",
	"created_at",
	"run_at",
	"token",
	"last_error",
	"failed_at",
}

// queueKeys 是由 keyPrefix 派生的 5 个固定 key；顺序即所有 Lua 脚本的 KEYS 顺序。
type queueKeys struct {
	ready      string
	delayed    string
	processing string
	dead       string
	tasks      string
}

func newQueueKeys(prefix string) queueKeys {
	base := prefix + ":tq:"
	return queueKeys{
		ready:      base + "ready",
		delayed:    base + "delayed",
		processing: base + "processing",
		dead:       base + "dead",
		tasks:      base + "tasks",
	}
}

func (k queueKeys) keys() []string {
	return []string{k.ready, k.delayed, k.processing, k.dead, k.tasks}
}

func (k queueKeys) field(id, suffix string) string {
	return id + ":" + suffix
}

// fields 按 taskFieldSuffixes 顺序拼出该 ID 的全部字段，供 HMGET/HDEL 使用。
func (k queueKeys) fields(id string) []string {
	out := make([]string, len(taskFieldSuffixes))
	for i, suffix := range taskFieldSuffixes {
		out[i] = k.field(id, suffix)
	}
	return out
}
