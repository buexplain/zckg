package zccron

import (
	"testing"
	"time"

	"github.com/buexplain/zckg/zclock"
)

// TestConfigRejectsBadInput Option 的非法取值必须在构造期就返回 error：
// 不能静默兜底，也不能拖到运行期才暴露
func TestConfigRejectsBadInput(t *testing.T) {
	cases := []struct {
		why  string
		opts []Option
	}{
		{"owner 为空", []Option{WithOwner("")}},
		{"锁 TTL 区间非法", []Option{WithLockTTL(0, time.Minute, 6)}},
		{"锁 TTL 区间倒挂", []Option{WithLockTTL(time.Minute, time.Second, 6)}},
		{"锁 TTL 下限低于 zclock 的 MinTTL", []Option{WithLockTTL(zclock.MinTTL-time.Millisecond, time.Minute, 6)}},
		{"周期除数非法", []Option{WithLockTTL(time.Second, time.Minute, 0)}},
		{"PTTL 除数非法", []Option{WithStuckPTTLDivisor(0)}},
		{"停机预算非法", []Option{WithStopTimeout(0)}},
		{"闸门预算非法", []Option{WithGateTimeout(0)}},
	}
	for _, tc := range cases {
		if s, err := New(testClient(), testKeyPrefix, tc.opts...); err == nil || s != nil {
			t.Errorf("%s：应返回 error 且不返回调度器，实际 (%v, %v)", tc.why, s, err)
		}
	}
}
