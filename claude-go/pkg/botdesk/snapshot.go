package botdesk

import (
	"github.com/anthropic/claude-go/pkg/botcontract"
)

// MergeBySeq 以 cur 为基准合并 incoming 快照，按 UpdatedSeq 单调保护防止旧快照回写。
//
// 语义：
//   - incoming 中某 key 在 cur 已存在时，仅当现有行 UpdatedSeq > 0 且
//     incoming.UpdatedSeq < 现有 UpdatedSeq 才判定为过期并忽略该行（seq 相等或更新则接受）。
//   - cur 中不存在的 key 直接加入。
//   - 返回值 ok 表示是否接受 incoming 快照：默认 true；仅当 len(incoming) > 0
//     且所有 incoming 行都因过期被忽略时返回 false（此时合并结果等价于排序后的 cur）。
//   - lastSeq 为服务端游标参考（用于 API 对称性，跨快照新旧游标判断由前端处理）。
func MergeBySeq(cur, incoming []botcontract.Subject, lastSeq int64) ([]botcontract.Subject, bool) {
	_ = lastSeq
	merged := make(map[string]botcontract.Subject, len(cur)+len(incoming))
	for _, s := range cur {
		merged[s.Key] = s
	}

	ignored := 0
	for _, in := range incoming {
		if ex, ok := merged[in.Key]; ok {
			if ex.UpdatedSeq > 0 && in.UpdatedSeq < ex.UpdatedSeq {
				ignored++
				continue
			}
		}
		merged[in.Key] = in
	}

	out := make([]botcontract.Subject, 0, len(merged))
	for _, s := range merged {
		out = append(out, s)
	}
	SortSubjects(out)

	ok := !(len(incoming) > 0 && ignored == len(incoming))
	return out, ok
}
