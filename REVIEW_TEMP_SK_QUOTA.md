# Review：临时 SK 余额上限（配额，用尽即拒）

在上一版「临时 SK + 按模型计费」之上，给**每一把**临时 SK 加一个**余额上限**：累计金额花到上限，
该密钥的调用立即被拒；管理员「充值」（调高上限）后自动恢复。

需求原文：「里面已经有了临时 sk 管理和模型计费，我希望给每个 sk 设置余额，当余额消耗到 0 时 sk 则无法调用」。

版本：`1.16.0-panel`（`cmd/server/main.go` 的 `appVersion`，上一版为 `1.15.0-panel`）。

**一句话概括实现**：密钥上多一个 `credit_limit` 字段，鉴权时比较 `credit_limit` 与已有的
`billed_credit`，`已消费 >= 上限` 就返回 402，不再转发上游。

---

## 0. 先看这个（六条口径）

| 问题 | 结论 |
|---|---|
| 余额存在哪？ | **不存**。只有一条算术：`剩余 = credit_limit - billed_credit`，`billed_credit` 是计费模块已有的累计值 |
| 不设上限会怎样？ | `credit_limit` 缺省 / `0` = **不限额**，行为与升级前逐位一致（老 `apikeys.json` 零回归） |
| 怎么充值？ | 把 `credit_limit` 调高（**已消费额不动**）→ 剩余自然变大 |
| 靠什么算钱？ | 已有的 `price_rules`。**没配价目表 → 金额恒 0 → 余额永不消耗**（面板显式提示） |
| 用尽返回什么？ | **HTTP 402**，OpenAI 信封 `code=insufficient_quota`；`/v1/messages` 同状态码、`error.type=invalid_request_error` |
| 判定发生在哪？ | 鉴权层 `authenticate()`，三协议（chat / messages / responses）共用一个出口 |

---

## 1. 为什么这么设计

### 1.1 只有一条算术，不存「剩余余额」字段

余额是 `credit_limit - billed_credit` 的**结果**，不是一个独立维护的数。

两份数字分开维护，迟早出现「已消费 12、剩余 8、上限 15」这种自相矛盾的状态，而对账时没人
说得清哪个是真的。只保留一份已消费额，任何时刻都只有一个真相；充值、改上限、取消限额都只是
改 `credit_limit` 一个字段。

### 1.2 `0` = 不限额，而不是「额度为 0」

这是零回归的关键：升级前签发的密钥 `apikeys.json` 里根本没有 `credit_limit`，反序列化出 `0`。
若把 `0` 解释成「余额 0」，升级当天**所有在用密钥会被同时拦死**——那是最坏的一种「行为变更」。

所以约定 `CreditLimit > 0` 才启用闸门，并且：
- `Unlimited()` = `!(CreditLimit > 0)`；
- 不限额时 `Remaining()` 返回 `+Inf`（而不是一个假的巨大数字），面板据此显示「不限额」；
- 负数 / `NaN` / `±Inf` 在上限上都没有合法含义，写入口一键归 `0`（`normalizeCreditLimit`）。
  `NaN` 尤其要在这里掐掉：它会让后续所有比较返回 `false`（既不耗尽也不放行），是最难排查的脏值。

### 1.3 充值 = 调高上限

管理员「加额度」的动作实现为 `CreditLimit += delta`，已消费额一动不动。上限 1、已用 1 → 充值 5
→ 上限 6、已用 1、剩余 5。

因此网关没有「预付款、扣减、退款、结算」那一套反向记账动作，也不会有「余额记账错了怎么冲正」
这个问题。

`TopUp` 刻意**不**给不限额的密钥加上限：「加额度」与「变成有限额」是两个不同的决定，不能由
一个按钮同时做出（`TestTopUpIgnoresUnlimitedKey`）。

### 1.4 金额口径沿用价目表（这是刻意的依赖）

余额扣的是 `billed_credit`，也就是**管理员自定价**的金额，不是上游真实扣的积分（`upstream_credit`
是另一个口径，只做展示）。没有 `price_rules` 的密钥金额恒为 0，余额永远不降、永远拦不住。

这是有意的取舍：没有价格就没有金额；若改成按上游积分扣，面板上「余额」与「金额」两列会对不上。
代价是「设了上限但忘了配价目表 = 门永远不落」，所以在三个地方都给了提示：
列表「余额」列、签发成功弹窗、编辑弹窗说明文字（`TestAppJSAkBalanceCell` 钉住第一条）。

### 1.5 判定放在鉴权层，而不是 `chatCompletions` 里

`/v1/chat/completions`、`/v1/messages`、`/v1/responses` 三条协议在 `internal/server` 里共用
`authenticate()` 这一个出口，一处判定即全覆盖。写进 `chatCompletions` 也行，但那样每加一个
新端点都得记得复制一次，漏一次就是一条绕过配额的旁路。

**已知副作用（有意接受）**：余额用尽时 `/v1/models` 与 `/status` 也一并 402。理由是一把「已停用」
的密钥不该还能拿模型清单——否则使用者会以为只是某个模型不可用，继续换模型重试，而问题根本不在模型上。
上下文里照旧挂着密钥元数据，方便上层记录「是谁」。

### 1.6 并发最多超支一个请求的量

准入在请求前判定（不占在途名额），消费额在响应结束后累加。并发打满时最多多放行一个请求的量。

要做到分毫不差得引入「预占 + 结算」，那会把请求路径变复杂，而这是借号用的额度、不是计费系统出账。
宁可偶尔多给一次，也不为此把主链路改复杂——这条写进了 `quota.go` 的文件头注释，避免后来人把它
当 bug 修。

---

## 2. 新增文件

### `internal/apikeys/quota.go`（95 行）

| 类型 / 函数 | 作用 |
|---|---|
| `balanceEpsilon = 1e-9` | 浮点容差：金额是按 token 乘出来的小数，1e-9 以内按 0 处理 |
| `normalizeCreditLimit(v)` | 负数 / `NaN` / `±Inf` → `0`（= 不限额） |
| `Key.Unlimited()` | 是否未设上限 |
| `Key.Remaining()` | 剩余额度；不限额 → `+Inf`，超支 → 钳到 `0`（不返回负数） |
| `Key.Exhausted()` | `BilledCredit >= CreditLimit - ε`（**等于上限即算用尽**） |
| `Store.SetCreditLimit(id, limit)` | 覆盖额度上限（`<=0` = 取消限额）；不存在 → `ErrUnknown`；同值 → 不写盘 |
| `Store.TopUp(id, delta)` | 上限加 `delta`；`delta <= 0` / 非有限值 → 静默 no-op；不限额密钥 → no-op |

为什么用 `已用 >= 上限 - ε` 而不是 `剩余 > 0`：按 token 乘出来的金额几乎不可能精确等于上限，
`0.9999999999` 这种残值会把密钥永远钉在「还能再用一次」上反复放行（`TestCreditLimitFloatingTolerance`）。

为什么单独一个文件：配额是「算错了也不会报错」的那一类逻辑——差一位、容差写反、`0` 的语义搞错，
全都能安静地跑下去，直到某天发现有人免费用了三个月。单独成文件配单独的测试文件，口径才能被逐条钉住。

### `internal/apikeys/quota_test.go`（306 行，8 个用例）

| 用例 | 钉住的语义 |
|---|---|
| `TestCreditLimitZeroMeansUnlimited` | `0` = 不限额；花掉一大笔也不耗尽；`Remaining()` 是 `+Inf` |
| `TestCreditLimitExhausts` | 花 1 / 上限 2 → 还剩 1；正好用尽算耗尽；超支时剩余钳 `0`、`BilledCredit > CreditLimit` |
| `TestCreditLimitNoPriceRulesNeverSpends` | 没有价目表金额恒 0、余额永不消耗（刻意的口径，不是 bug） |
| `TestSetCreditLimitAndTopUp` | 充值只改上限不动已用；非法充值 no-op；`0`/负数/`NaN` 归 0；未知 id → `ErrUnknown`；上限随密钥落盘 |
| `TestTopUpIgnoresUnlimitedKey` | 不限额密钥被「充值」不会变成有限额 |
| `TestCreditLimitOldFileCompat` | 手写一份没有 `credit_limit` 的老 `apikeys.json`：读出来不限额、已有消费额保留；补设上限后立刻按新口径判定 |
| `TestCreditLimitFloatingTolerance` | `0.1+0.2` vs `0.3` 算用尽；`0.3-5e-10` 算用尽；`0.1` vs `0.3` 不算 |
| `TestCreditLimitStatusUnaffected` | 配额不污染 `Status()`（仍返回 `active`），「是否用尽」由上层面叠加 |

---

## 3. 修改文件（逐文件：改了什么、为什么）

### `internal/apikeys/apikeys.go`

| 改动 | 原因 |
|---|---|
| `ErrExhausted` | 与 `ErrExpired` / `ErrRevoked` 并列的拒绝原因，供网关映射 402 |
| `Key` 新增 `CreditLimit float64`（tag `json:"credit_limit,omitempty"`） | `omitempty` 让不限额（0）不写进 JSON，老文件的形态保持不变 |
| 新增 `type Spec`（Name / TTL / Models / Note / PriceRules / CreditLimit）与 `Store.CreateWith(Spec)` | 签发参数已到 6 个，继续加位置参数的话调用处就是一串裸值，加字段每个调用点都要改一遍 |
| `Create` / `CreateWithRules` 改为委托 `CreateWith` | 兼容既有调用方（含既有测试），新逻辑只有一处 |

> 白名单 / 价目表 / 余额上限与密钥**同一次落盘写入**，不会留下「签发成功、设上限失败」的半截状态。

### `internal/server/apiauth.go`

| 改动 | 原因 |
|---|---|
| `authenticate()` 命中密钥后判 `key.Exhausted()`，用尽则返回 `authResult{err: ErrExhausted, tempKey: key, isTemp: true}` | 三协议共用的唯一出口，见 §1.5 |
| 新增 `authStatus(err)` → 402 / 401 | 只有余额用尽是 402（可充值解决的额度问题），其余是 401（身份问题）；两者使用者的下一步动作完全不同（找管理员充值 vs 检查密钥贴错） |
| 新增 `authErrorCode(err)` → `insufficient_quota` / `invalid_api_key` | 客户端可以按 `code` 分支处理；其余保持历史值，零回归 |
| `authErrorMessage` 增加余额用尽文案 | `this API key has run out of balance, please ask the administrator to top up`——直接告诉使用者该找谁 |

### `internal/server/handler.go`

`withAuth` / `withAuthAnthropic` 的错误分支从「写死 401 + 固定 code」改成走 `authStatus` /
`authErrorCode` / `anthropicAuthErrorType`。两个包装函数各改两行，语义全部收在 `apiauth.go` 里。

### `internal/server/anthropic.go`

新增 `anthropicAuthErrorType(err)`：余额用尽 → `invalid_request_error`，其余 → `authentication_error`。

**为什么不复用 `anthropicErrorType(status, code)`**：402 在那张映射表里没有条目，会落到兜底的
`api_error`——Anthropic SDK 把 `api_error` 当服务端故障并**自动重试**，而余额用尽重试一万次也不会
变好。Anthropic 官方对「额度不足」用的正是 `invalid_request_error`（`credit balance is too low`），
这里对齐同一口径。

### `internal/panel/apikeys.go`

| 改动 | 原因 |
|---|---|
| `apiKeyView.MarshalJSON` 新增 `credit_limit` / `spent` / `remaining` | 前端「余额」列需要三个数；`spent` 与 `billed_credit` 同值，另起名字只为让 `余额 = credit_limit - spent` 读起来自洽 |
| `remainingOrNil(k)`：不限额 → `null` | 给巨大数字或 `-1` 都会被前端当真实额度画进进度条；显式 `null` 让前端只需一处判断（「字段没来」与「不限额」不必区分） |
| 新增 `newAPIKeyView(k, now)`：`active` + 已用尽 → `status = "exhausted"` | 状态筛选、状态徽标、「是否还能调用」三处必须同源；各自拿 `remaining` 比 0，迟早出现「筛得出『已用尽』、徽标却写生效中」。过期 / 撤销保持原状态（那才是第一个会被撞到的原因） |
| `apiKeyCreate` 接收 `credit_limit` | 签发即可设额度；走 `Spec` 一次写入 |
| `apiKeyUpdate` 用 `*float64` 接收 `credit_limit` | **缺省 = 不改**。用值类型会让「只改到期时间」的请求把上限静默清成 0（= 取消限额），而这种事故只在「下个月发现超支」时才暴露 |
| 新增 `apiKeyTopUp`：`POST /panel/api/apikeys/{id}/topup` | 与「改上限」分开：编辑弹窗里填的是**总额**，充值要的是**增量**。让管理员自己算「已用 + 要加的」，算错就是超发或欠发 |
| `fmtLimit(v)` | 日志里 `0` 打成 `unlimited`，比打印一个 `0` 更难误读 |

`apiKeyTopUp` 的入参校验：`amount <= 0`、缺字段、空 body、非 JSON 一律 400（**不**静默当 no-op——
那会让管理员以为充值成功了）。未知 id → 404。`TempKeys` 未注入 → 501。

### `internal/panel/panel.go`

一行路由：`POST /panel/api/apikeys/{id}/topup`（`withAuth`，管理员密钥）。

### `internal/panel/index.html`

- 密钥表头新增「余额」列（共 **11** 列）；
- 状态筛选下拉新增「已用尽」（`value="exhausted"`）；
- 签发/编辑弹窗新增「余额上限」输入框（`#akLimit` + `#akLimitHint`），文案写明
  「单位与计费规则一致」「改这里等于改总额度，只想加额度请用列表里的充值」「没有配计费规则时
  余额不会消耗」；
- 新增 `.akbar` 一组 CSS：4px 高的进度条，颜色沿用 `ok` / `warn` / `bad` 三档（与状态徽标同一套语义），
  不引入图表库。

### `internal/panel/app.js`（+100 / -6）

| 改动 | 原因 |
|---|---|
| `AK_STATUS.exhausted` = `warn` / 「已用尽」 | 与「已到期」分开显示，否则管理员会去续期，而问题在额度上 |
| 新增 `akBalanceCell(k)` | 「余额」列：`剩余 / 上限` + 进度条；不限额显示 tag「不限额」且**不画进度条**（`0/0` 会被读成额度用光）；设了上限但没有 `price_rules` 时提示「未配计费规则，余额不会消耗」；用尽时提示「已用尽，调用将被拒（402）」；超支把剩余钳到 0（不显示负数） |
| 新增 `akTopUp(id)` | 弹一个 `prompt` 问**增量**，默认值给「当前剩余」（最常见的意图是「补满」）；非正数直接 toast 拒绝 |
| 「充值」按钮只在 `credit_limit > 0` 时出现 | 不限额的密钥加额度无意义（服务端也会忽略），摆个按不出效果的按钮比不摆更糟 |
| 「已用尽」也显示「立即到期 / 撤销」 | 它仍是可用态（只是额度为 0），否则唯一的操作只剩充值，想直接停用还得先去编辑里改上限 |
| `akNote` 增加「· N 把已用尽」计数 | 混进「生效中」会让管理员以为对方还能用，只报失效数又会让它彻底隐身 |
| `openAkDialog` 回填 `#akLimit`（0 → 留空，而不是显示 0） | 显示 0 会被读成「额度是 0」 |
| `submitAkDialog` 无条件提交 `credit_limit`（空 → 0） | `credit_limit` 一直随列表返回、缺省本就是 0（= 不限额），不存在 `price_rules` 那种「老后端没返回导致被清空」的风险；前端仍先校验「不小于 0 的数字」 |
| `showAkPlain` 签发成功弹窗加一行余额说明 | 设了上限却没配规则 = 闸门永远不落，必须当场说清（`⚠ 无计费规则，余额不会消耗`） |
| `colspan="10"` → `"11"`（密钥表三处） | 新增一列；`TestIndexAKTableColumnCount` 钉住表头列数 ≡ `colspan` |

### `README.md`

- 功能表「临时 SK 管理」条目补「可选设余额上限」并链接本文；
- 「密钥」视图行、面板 API 表（新增 `topup`）、两层密钥对比表（新增「余额上限」行）、签发示例（加 `credit_limit`）；
- 新增整节 **### 余额上限（配额，可选）**：一条算术、口径与边界、三个 curl 示例；
- 「管理与安全」「关键断言」表同步；把原来「不做配额拦截」的两句改写为「已支持余额拦截，仍不做 QPS / 并发 / 每日 token 上限」。

### `cmd/server/main.go`

`appVersion` → `1.16.0-panel`。

---

## 4. 拒绝语义（状态码与错误信封）

| 端点 | 状态码 | 信封 | code / type | message |
|---|---|---|---|---|
| `/v1/chat/completions` · `/v1/responses` · `/v1/models` · `/status` | `402` | OpenAI `{"error":{...}}` | `code = insufficient_quota` | `this API key has run out of balance, please ask the administrator to top up` |
| `/v1/messages` · `/v1/messages/count_tokens` | `402` | Anthropic `{"type":"error","error":{...}}` | `error.type = invalid_request_error` | 同上 |
| 其余鉴权失败（未知 / 过期 / 撤销） | `401` | 同上对应形态 | `invalid_api_key` / `authentication_error` | 保持原样，零回归 |

- **为什么不是 401**：401 是身份问题，客户端通常会去重签或提示「密钥无效」；这里密钥本身完全有效，
  缺的是额度。混成 401 会让使用者走错第一步。
- **为什么 Anthropic 不用 `api_error`**：见 §3 的 `anthropicAuthErrorType`。
- **402 的 `code` 用 OpenAI 官方值**（`insufficient_quota`），而不是自造的 `balance_exhausted`——
  现成 SDK / 客户端大多对 `insufficient_quota` 有分支处理，自造值等于要求对方改代码。

---

## 5. 数据兼容与落盘

- `credit_limit` 与密钥、价目表、用量行写在**同一份** `apikeys.json`（`0600`，tmp+rename 原子写）；
- 老文件没有该字段 → 反序列化为 `0` → **不限额**，无需迁移（`TestCreditLimitOldFileCompat`）；
- `omitempty`：不限额的密钥不会在文件里多出一个 `"credit_limit":0`，文件形态与升级前一致；
- 所有写操作（`CreateWith` / `SetCreditLimit` / `TopUp`）都走 `Store.mutate` / `saveLocked`，
  与撤销、改期同一条路径；**值没变化就不落盘**（`SetCreditLimit` 同值直接返回 `nil`）；
- 读路径零开销：`Exhausted()` 只是两次浮点比较，`Lookup` 本来就要拿密钥元数据。

---

## 6. API 契约

### 签发（`POST /panel/api/apikeys`）

```json
{
  "name": "张三",
  "ttl_hours": 24,
  "models": ["cn:deepseek*"],
  "note": "外包",
  "credit_limit": 10,
  "price_rules": [{"model": "", "per_request": 0.01}]
}
```

`credit_limit` 省略 / `0` / 负数 / `null` = 不限额（负数在服务端归一化为 0，**不**报错——上限没有
「负」这种合法含义）。`price_rules` 省略或 `[]` = 不计费（此时余额永不消耗）。

### 改上限（`POST /panel/api/apikeys/{id}/update`）

| 传值 | 效果 |
|---|---|
| 不传 / `null` | **不改** |
| `0` | 取消限额（回到不限额） |
| `> 0` | 覆盖为新的上限（已消费额不动；调到当前已用之下 = 立即停用） |
| 负数 / `NaN` | 归一化为 0（= 取消限额） |

### 充值（`POST /panel/api/apikeys/{id}/topup`）

```json
{"amount": 5}
```

- `amount <= 0`、缺字段、空 body → **400**（`amount must be greater than 0`）；
- 未知 id → 404；`TempKeys` 未注入 → 501；
- 不限额的密钥 → `200` 但额度不变（服务端 no-op，面板不显示这个按钮）。

### 列表（`GET /panel/api/apikeys`）新增字段

```json
{"id":"k_ab12cd34ef56","credit_limit":10,"spent":3.5,"remaining":6.5,"status":"active"}
```

不限额时：`credit_limit: 0`、`remaining: null`、`status` 仍为 `active`。

---

## 7. 面板交互

| 位置 | 显示 |
|---|---|
| 列表「余额」列 | `6.5 / 10` + 进度条；≥80% 变 `warn`，用尽变 `bad` + 「已用尽，调用将被拒（402）」；不限额 → tag「不限额」 |
| 列表「状态」 | `exhausted` → 徽标「已用尽」（warn 色），可与「已到期 / 已撤销」区分 |
| 列表筛选 | 下拉新增「已用尽」 |
| 操作列 | 设了上限才有「充值」；`exhausted` 仍给「立即到期 / 撤销」 |
| 计数行 | 「N 把生效中 · M 把已用尽」 |
| 签发 / 编辑弹窗 | 「余额上限（留空 / 0 = 不限额）」输入框 + 口径说明 |
| 签发成功弹窗 | 「余额上限：10（用尽即拒）」或「（⚠ 无计费规则，余额不会消耗）」；不限额显示「余额：不限额」 |

---

## 8. 边界与「本期不做」

- **不做预占 / 结算**：并发最多超支一个请求的量（§1.6），不是分毫不差的账。
- **不做按次 / 按天封顶、不做 QPS / 并发 / 每日 token 限流**：只有「累计金额」这一个维度。
- **不做多币种与汇率**：`credit_limit` 的单位就是你给 `price_rules` 定的单位，网关不换算。
- **不按上游积分扣**：`upstream_credit` 只展示，不参与准入（否则面板两列对不上）。
- **`/v1/models` 与 `/status` 在余额用尽时也会 402**：有意为之（§1.5）。
- **管理员密钥不受任何配额影响**：`authenticate()` 先认管理员密钥。
- **多实例不共享额度**：与密钥表一样是「本进程内存 + 单文件」，多副本各记各的。

---

## 9. 测试

本轮新增 13 个用例，全部实际跑过（`go test ./... -count=1` 全绿）。

| 文件 | 用例 | 覆盖 |
|---|---|---|
| `internal/apikeys/quota_test.go`（新增） | 8 个（见 §2） | 算术 / 容差 / 0 语义 / 充值 / 老文件兼容 / 落盘 |
| `internal/server/apiauth_test.go` | `TestTempKeyBalanceExhausted` | 端到端：首次放行并把额度花到 0 → 402 `insufficient_quota` → 被拒请求**不再记账** → `/v1/messages` 402 `invalid_request_error` → `/v1/models` 也 402 → `TopUp` 后立即恢复 → 管理员密钥不受影响 |
| 同上 | `TestTempKeyUnlimitedNeverBlocked` | 不限额密钥连打三次都放行，且金额照常累计（零回归底线） |
| `internal/panel/apikeys_test.go` | `TestAPIKeysCreditLimit` | 签发带 `credit_limit` / 列表透出 `spent` 与 `remaining` / update 缺省不改 / 用尽后 `status=exhausted` / `0` 取消限额后 `remaining` 为 `null` / 负数归 0 |
| 同上 | `TestAPIKeyTopUp` | 增量充值（1+5=6、已用仍 1、状态回到 active）/ `0`、负数、缺字段 → 400 / 未知 id → 404 / 未开功能 → 501 |
| `internal/panel/frontend_test.go` | `TestAppJSAkBalanceCell` | 真跑 node + vm：不限额（含缺字段）显示「不限额」且**不画进度条** / 剩余 10 / 90% 给 warn / 超支显示「已用尽」+ bad 且不出现负数 / 缺 `spent` 回退 `billed_credit` / 设了上限但无规则时提示「未配计费规则」 |
| 同上（既有） | `TestIndexAKTableColumnCount` | 表头 11 列 ≡ app.js 里密钥表的 `colspan` |

---

## 10. 验证

Go 工具链 go1.27.2 windows/amd64，Node v18.20.8，以下检查**全部实际执行**：

| 检查 | 结果 |
|---|---|
| `go build ./...` | exit 0 |
| `go vet ./...` | exit 0 |
| `gofmt -l`（本次涉及 / 新增的 12 个 Go 文件） | 无输出 |
| `node --check internal/panel/app.js` | 通过 |
| `go test ./... -count=1` | **全绿**（20 个包：16 ok + 4 无测试文件） |

> `gofmt -l` 的注意点：仓库文件是 UTF-8 无 BOM + **CRLF**，直接在 Windows 上跑 `gofmt -l ./internal`
> 会对整棵树报格式问题（换行符差异），属于误报。本次的做法是把源码复制到临时目录并转成 LF 后再
> 检查——本次改动涉及的文件一个都没有出现在输出里（输出的 8 个文件是本次未触碰的历史文件）。

`go test -race` 本机仍跑不了（Windows 下需要 cgo + gcc，本机无 C 工具链），建议 Linux CI 补一次
`CGO_ENABLED=1 go test -race ./internal/apikeys ./internal/server ./internal/panel`。

---

## 11. 改动文件清单

| 文件 | 类型 | 说明 |
|---|---|---|
| `internal/apikeys/quota.go` | 新增 95 行 | 容差 / `Unlimited` / `Remaining` / `Exhausted` / `SetCreditLimit` / `TopUp` |
| `internal/apikeys/quota_test.go` | 新增 306 行 | 8 个口径用例 |
| `internal/apikeys/apikeys.go` | +39 / -9 | `ErrExhausted`、`Key.CreditLimit`、`Spec` + `CreateWith`、`Create*` 委托 |
| `internal/server/apiauth.go` | +38 / -2 | 鉴权层余额闸门、`authStatus` / `authErrorCode` / 文案 |
| `internal/server/handler.go` | +5 / -2 | 两个 `withAuth*` 用新状态码与错误码 |
| `internal/server/anthropic.go` | +16 | `anthropicAuthErrorType`（402 → `invalid_request_error`） |
| `internal/server/apiauth_test.go` | +127 | +2 个端到端用例 |
| `internal/panel/apikeys.go` | +115 / -14 | 视图透出三字段、`newAPIKeyView`、create/update 接收、`apiKeyTopUp`、`fmtLimit` |
| `internal/panel/panel.go` | +1 | 一行路由 `topup` |
| `internal/panel/apikeys_test.go` | +178 | +2 个用例 |
| `internal/panel/index.html` | +13 / -1 | 余额列、筛选项、额度输入框、`.akbar` CSS |
| `internal/panel/app.js` | +100 / -6 | `akBalanceCell` / `akTopUp` / `exhausted` 状态 / 计数 / 回填 / colspan |
| `internal/panel/frontend_test.go` | +91 | +1 个 node 用例 |
| `README.md` | +46 / -7 | 功能表、密钥视图、面板 API 表、密钥对比表、新增「余额上限」整节 |
| `REVIEW_TEMP_SK_BILLING.md` | +3 / -3 | §8 的两条「不做配额 / 不做充值」改为「已补充 / 已实现」 |
| `REVIEW_API_KEYS.md` | +3 / -2 | §7 边界里「不做配额类限制」一条改为「已补充余额上限」，并指向本文 |
| `cmd/server/main.go` | +1 / -1 | `appVersion` → `1.16.0-panel` |
