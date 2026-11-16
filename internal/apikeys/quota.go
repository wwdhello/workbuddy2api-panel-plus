// 临时 SK 的余额（配额）：给每把密钥设一个上限，用尽即拒。
//
// 设计取舍：
//   - **只有一条算术**：剩余 = CreditLimit - BilledCredit。不在 Key 里再存一个
//     “剩余余额”字段。两份数字一旦分开维护，迟早出现「已消费 12、剩余 8、上限 15」
//     这种自相矛盾的状态，而对账时没人说得清哪个是真的。
//   - **充值 = 调高上限**：管理员给使用者加额度，就是把 CreditLimit 往上调；
//     已消费额不动，剩余自然变大。因此没有「退款 / 结算」这类反向记账动作。
//   - **0 = 不限额**（默认）：老 apikeys.json 里没有 credit_limit 字段，反序列化
//     出 0，行为与上线前完全一致——零回归。
//   - **扣减依赖 PriceRules**：余额按「自定价」口径扣（BilledCredit）。没配价目表
//     的密钥金额恒为 0，余额永远不降，也就永远不会被拦。这是刻意的：没有价格就
//     没有金额，凭空按上游积分扣会让「余额」与「金额」两列对不上。面板对「设了
//     上限但没定价」的密钥有显式提示。
//   - **准入在请求前、累计在请求后**：余额判定发生在选号之前（不占在途名额），
//     而消费额在响应结束后才累加。因此并发请求最多可能超支「一个请求」的量——
//     要做到分毫不差得预占 + 结算，成本远大于收益（这是借号用的额度，不是计费
//     系统出账）。宁可偶尔多给一次，也不为此把请求路径变复杂。
package apikeys

import (
	"math"
	"time"
)

// balanceEpsilon 浮点比较容差：金额是按 token 乘出来的小数，1e-9 以下按 0 处理。
// 用「已用 >= 上限 - ε」而不是「剩余 > 0」，避免 0.9999999999 这种残值把密钥
// 永远钉在「还能再用一次」的状态上反复放行。
const balanceEpsilon = 1e-9

// normalizeCreditLimit 清洗上限：负数 / NaN / ±Inf 一律归 0（= 不限额）。
//
// 负数在上限上没有合法含义；NaN 会让后续所有比较都返回 false（既不耗尽也不
// 放行），是最难排查的一类脏值，在写入口就掐掉。
func normalizeCreditLimit(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
		return 0
	}
	return v
}

// Unlimited 报告该密钥是否未设余额上限（0 = 不限额）。
func (k Key) Unlimited() bool { return !(k.CreditLimit > 0) }

// Remaining 返回剩余额度。不限额时返回 +Inf（调用方据此显示「不限额」，而不是
// 一个假的巨大数字）；已超支时返回 0（不返回负数——界面上「剩余 -0.4」只会让人
// 以为记账坏了，超支可以从「已用」与「上限」两列看出来）。
func (k Key) Remaining() float64 {
	if k.Unlimited() {
		return math.Inf(1)
	}
	left := k.CreditLimit - k.BilledCredit
	if left <= balanceEpsilon {
		return 0
	}
	return left
}

// Exhausted 报告余额是否已用尽（此时网关拒绝该密钥的调用）。
func (k Key) Exhausted() bool {
	if k.Unlimited() {
		return false
	}
	return k.BilledCredit >= k.CreditLimit-balanceEpsilon
}

// SetCreditLimit 设置余额上限（<=0 = 取消限额）。已消费额不变，因此把上限调到
// 当前已用之下等同于「立即停用」，调高则等同于「充值」。
//
// 返回值：id 不存在 → ErrUnknown；落盘失败 → 底层错误；值未变化 → nil（不写盘）。
func (s *Store) SetCreditLimit(id string, limit float64) error {
	v := normalizeCreditLimit(limit)
	return s.mutate(id, func(k *Key, now time.Time) bool {
		if k.CreditLimit == v {
			return false
		}
		k.CreditLimit = v
		return true
	})
}

// TopUp 给密钥加额度（delta <= 0 / 非有限值 = 无意义，直接返回 nil）。
// 不限额的密钥不会被顺手加上限——「加额度」与「变成有限额」是两个不同的决定。
func (s *Store) TopUp(id string, delta float64) error {
	if !(delta > 0) || math.IsInf(delta, 0) || math.IsNaN(delta) {
		return nil
	}
	return s.mutate(id, func(k *Key, now time.Time) bool {
		if k.Unlimited() {
			return false
		}
		k.CreditLimit += delta
		return true
	})
}
