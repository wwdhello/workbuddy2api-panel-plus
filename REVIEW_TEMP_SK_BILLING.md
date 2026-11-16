# Review：临时 SK 按模型计费（可选的价目表 + 用量明细）

本次改动给上一版新增的**临时 SK** 挂上**可选的计费统计**：签发 / 编辑密钥时可以填一张
「按模型」的价目表，网关每次成功请求按当时的规则算钱累加；**不填价目表则行为与上一版完全一致**
（只统计请求数与 Token，金额恒为 0）。

版本：`1.15.0-panel`（`cmd/server/main.go` 的 `appVersion`，上一版为 `1.14.0-panel`）。

需求原文：「给这个临时的 sk 挂上计费统计，临时 sk 里发放的模型可以写计费规则方便使用统计也可以不写」。

**一句话概括实现**：把「这次请求用了哪个上游模型、多少 token、多少缓存命中」记进密钥的
**按模型累计行**，顺手用**当次命中的规则**算一笔金额加进同一个累计值。规则表本身只是密钥上的
一个字段，空数组 = 不计费。

---

## 1. 为什么这么设计（三个关键取舍）

### 1.1 规则可选，而不是必填

不是所有管理员都想给临时 SK 定价（借给同事自用、内部试用、只想看看用量）。强制填价格只会
让人随便写个数字，**假数据比没有数据更糟**——后面所有统计都被污染了。所以：

| 价目表 | 行为 |
|---|---|
| 空（默认） | 只累计 请求数 / 输入输出 Token / 缓存命中，`billed_credit` 恒为 0 |
| 有 | 命中规则的模型额外累计金额；**没被任何规则覆盖的模型仍然只计用量** |

两种密钥走**同一条代码路径**（`apikeys.Store.Record`），不存在「计费密钥专用逻辑」这种第
二套实现——两套实现迟早算出不一致的请求数。

### 1.2 金额在**写入时**算，不在**读取时**反推

常见做法是存「累计 token」、读的时候乘当前单价。这里没这么做：

- 单价改了以后，历史账会**跟着变**——那是最典型的「对不上账」；
- 缓存命中率、每请求固定费这类口径没法事后反推；
- 反推需要把「累计 token」按模型拆开再乘，等于每次读都要重算一遍。

代价是每个成功请求多一次极小浮点乘法，可忽略。**改规则只影响之后的请求**，历史行原样保留
（`TestPriceRulesAndUsagePersist` + `TestSetPriceRulesClearsBilling` 钉住这个语义）。

### 1.3 两套账并存：`billed_credit` 与 `upstream_credit`

| 字段 | 含义 | 谁产生 |
|---|---|---|
| `billed_credit` | 按**管理员价目表**算出的应计金额 | 本网关（`billing.go`） |
| `upstream_credit` | 上游 `usage.credit` 实际扣掉的额度 | 上游返回 |

两者口径不同（一个是自定价、一个是平台真扣），所以**并列展示而不是合并**。上游没报过 credit
时 `upstream_credit` 不出现在 JSON 里（`UpstreamCreditSamples == 0`）——输出一个 `0` 会被读成
「上游扣了 0」，那是错的。

---

## 2. 新增文件

### `internal/apikeys/billing.go`（321 行）

| 类型 / 函数 | 作用 |
|---|---|
| `PriceRule` | 单条规则：`Model` / `PromptPer1M` / `CompletionPer1M` / `CacheHitPer1M *float64` / `PerRequest` |
| `PriceRule.Cost(prompt, completion, cacheHit)` | 一次请求的金额；脏输入（负 token、`hit > prompt`、NaN/Inf）全部钳到安全值 |
| `PriceRule.IsZero()` | 规则是否「什么都不收」 |
| `modelPatternMatch(pattern, realm, bare)` | 模型匹配，**与白名单共用同一套语义**（见 §4） |
| `Key.ruleFor(realm, bare)` | 选规则：具体规则优先，兜底（`Model == ""`）最后 |
| `ModelUsage` | 一个模型的累计行（请求 / 输入 / 输出 / 缓存命中与未命中 / 金额 / 上游额度 / `Billed`） |
| `Delta` | 一次成功请求的增量（由网关侧填好，本包只负责累计） |
| `Store.Record(id, Delta)` | 累计 + 计费 + 置脏（**不做磁盘 IO**，交后台 flusher） |
| `Store.UsageRows(id)` | 按模型拆分的用量**副本**（面板明细用） |
| `Store.SetPriceRules(id, rules)` | 覆盖价目表（`nil`/空 = 不计费） |
| `NormalizePriceRules(rules)` | 去空白、负价归零、按模型模式去重（保序） |
| `DescribePriceRules(rules)` | 单行描述（写日志用） |

**为什么单独一个文件而不是塞进 `apikeys.go`**：计费是唯一「算错了也不会报错」的模块——金额只是
个数字，少算一位、多算一位、兜底规则抢了具体规则的位，全都能安静地跑下去。单独成文件配单独的
测试文件（`billing_test.go`），口径可以被逐条钉住。

### `internal/apikeys/billing_test.go`（368 行，11 个用例）

`TestPriceRuleCost`（含 hit 钳制 / nil vs 0 / 每请求费）、`TestPriceRuleCostDirtyInputs`、
`TestRuleForPrecedence`、`TestNormalizePriceRules`、`TestRecordAccumulatesAndBill`、
`TestRecordUnknownKeyIsNoop`、`TestTouchDelegatesToRecord`、`TestPriceRulesAndUsagePersist`、
`TestUsageRowsIsCopy`、`TestSetPriceRulesClearsBilling`、`TestDescribePriceRules`。

---

## 3. 修改文件（逐文件：改了什么、为什么）

### `internal/apikeys/apikeys.go`

| 改动 | 原因 |
|---|---|
| `Key` 新增 `PriceRules []PriceRule` | 价目表就是密钥的一个字段，与密钥**同一次落盘写入**，不会留下「签发成功、设规则失败」的半截状态 |
| `Key` 新增 `PromptTokens` / `CompletionTokens` / `CacheHitTokens` / `CacheMissTokens` / `BilledCredit` / `UpstreamCredit(+Samples)` / `Usage []ModelUsage` | 之前的 `TotalTokens` 只有总和，看不出钱花在哪个模型上 |
| 新增 `Store.CreateWithRules(...)`，`Create(...)` 委托给它 | 兼容既有调用方（含既有测试），新逻辑只在一处 |
| `AllowsModel` 内部改调 `modelPatternMatch` | **白名单与计费规则必须是同一套匹配语义**，否则会出现「白名单放行的模型算不出钱」这种没人能解释的现象 |
| `Touch` 改为委托 `Record(Delta{Model: "(unknown)"})` | 保留旧接口兼容，但「怎么算一次请求」只保留一处实现 |

> `Touch` 的旧语义（只有请求数与总 token）**逐位保留**，只是现在会额外产生一条
> `cn:(unknown)` 的用量行——对面板而言这是「未知模型」的可见化，不是行为回归。

### `internal/server/apiauth.go`

- `touchTempKey(r, tokens, ip)` → `touchTempKey(r, tempKeyDelta)`；
- 新增 `tempKeyDelta` 结构（realm / 模型 / 各 token / 缓存 / 上游额度 / IP）。

**为什么不直接复用 `pool.TokenUsageDelta` 或 `usage.Delta`**：那两个结构各带本包之外的字段语义，
直接复用会让临时 SK 的账目口径随它们漂移（比如 `usage` 加了个字段，就没人知道该不该计费）。
显式定义一份「临时 SK 的账要哪些东西」，边界才稳。

### `internal/server/handler.go`

`chatCompletions` 的 defer 从「传 totalTokens」改成「传完整 delta」，且**模型名传的是实际上游裸模型名 + realm**，
不是客户端原始模型名；仍然只对 `2xx/3xx` 计账。

**为什么用上游裸模型名**：临时 SK 的价目表按「真正调用的模型」折算。客户端写 `claude-x` 而网关
映射到 `glm-5.2` 时，账单要记在 `glm-5.2` 名下——那才是成本发生的地方。反之记 `claude-x`
会让管理员无法用上游模型名去核价。

**为什么只对成功请求计账**：失败是上游或请求本身的问题，既不该收钱，也会把「失败重试」和
「真实用量」混成一团（`TestTempKeyBillingSkipsFailedRequest`）。

### `internal/panel/apikeys.go`

| 改动 | 原因 |
|---|---|
| `apiKeyView.MarshalJSON` 透出 `price_rules` / `prompt_tokens` / `completion_tokens` / `billed_credit` / `cache_hit_tokens` / `cache_miss_tokens` / `upstream_credit` | 前端「金额」列与明细弹层依赖这些字段；`Hash` 仍然挡在响应之外 |
| `upstream_credit` 只在 `Samples > 0` 时输出 | 见 §1.3 |
| `apiKeyCreate` 接收 `price_rules` | 签发即可定价 |
| `apiKeyUpdate` 用 `*[]PriceRule` 接收 | **缺省/`null` = 不改；`[]` = 清空**。用值类型会把「前端没传」当成清空——编辑一次到期时间就把价目表抹掉 |
| 新增 `apiKeyUsage`：`GET /panel/api/apikeys/{id}/usage` | 按模型明细，按 `billed_credit` 倒序（管理员打开明细首先想看哪个模型在花钱），同额按 token、再按模型名排 |

**明细为什么直接来自 `Key.Usage` 而不是全局 `usage.Recorder`**：全局桶是「小时 × 账号 × 模型」，
**没有密钥维度**，反查不出「这把密钥用了多少」；而且全局桶会按保留期折叠/丢弃，密钥账目是给使用者
对账用的，不能跟着过期。

### `internal/panel/panel.go`

一行路由：`GET /panel/api/apikeys/{id}/usage`（`withAuth`，管理员密钥）。

### `internal/panel/index.html`

- 密钥表头新增 **金额** 列（共 10 列）；
- 新增 CSS 块「临时 SK：计费规则编辑器」（`.akrule` / `.akrules-empty` / `#akUsageBox`），
  让 5 列输入表在弹窗里不被默认 `width:100%` 的 input 撑爆，数字右对齐便于竖着比价；
- 签发弹窗新增「计费规则」编辑区（`#akRulesBody` / `#akRulesEmpty` / `#btnAkAddRule`）；
- 新增 `#akUsageVeil` 明细弹层（`#akUsageBody` / `#akUsageWho` / `#akUsageNote` / `#btnAkUsageClose`）。

### `internal/panel/app.js`（+165 行）

新增函数：`akRuleRow` / `akRulesSync` / `akSetRules` / `akCollectRules` / `akRulesSummary` /
`akMoneyCell` / `openAkUsage` / `renderAkUsage`；`openAkDialog` 回填规则并切换标题与按钮文案；
`submitAkDialog` **只在规则真的改过时**才提交 `price_rules`。

| 细节 | 原因 |
|---|---|
| 规则用 **DOM 行**而不是 JS 数组维护 | 输入框就是唯一数据源，不存在「模型对象与界面不同步」；输入过程中不会因重渲染丢焦点 |
| 整行空白 → 丢弃；负数/非数字 → 0 | 服务端也归一化，前端只是少一次往返；「点了添加又没填」不该留一条空规则 |
| 缓存列留空 → **不传**该键；填 0 → 显式传 `0` | `nil` = 命中按输入价，`0` = 缓存免费，两种账完全不同 |
| `colspan="9"` → `"10"`（密钥表三处） | 新增了一列，`TestIndexAKTableColumnCount` 钉住 |
| `price_rules` 仅在 `JSON.stringify(rules) !== akRulesInit` 或新建时提交 | 老版本后端不返回 `price_rules` 时，编辑弹窗会渲染成空表；无条件提交就会**静默清空**既有价目表。服务端语义是「缺省 = 不改」，不传最安全 |
| 无规则时金额列显示「不计费」而不是 `0` | `0` 会被读成「用了但没收钱」 |
| 明细里未定价的行显示「不计费」，合计只累加 `billed` 的行 | 把没定价的模型算进合计会得出一个假总额 |

### `README.md`

「密钥」视图行、「临时 SK」小节（新增价目表语法与口径说明）、面板 API 表（新增 `/usage` 端点）、
功能表条目一并对齐。

---

## 4. 价目表语法（与白名单完全一致）

| 写法 | 含义 |
|---|---|
| （空） | **兜底价**：只在没有任何具体规则命中时使用 |
| `cn:glm-5.2` | 精确：CN 域的这个模型 |
| `glm-5.2` | 裸名：任意域（cn / global）的这个模型 |
| `cn:claude*` / `deepseek*` | 前缀通配（`*` 只能放末尾） |

**匹配顺序**：先扫具体规则（首个命中即用），最后才用兜底。顺序反过来，所有模型都会按兜底价
计费，而面板上「金额有数」，**这个 bug 极难被发现**——所以 `TestRuleForPrecedence` 里故意把
兜底规则写在数组最前面。

### 计费公式

```
cost = PerRequest
     + miss_tokens      / 1M × PromptPer1M
     + cache_hit_tokens / 1M × (CacheHitPer1M ?? PromptPer1M)
     + completion_tokens/ 1M × CompletionPer1M
```

- 单位统一「每 1M token」，与面板用量页的 `credits / 1M` 口径一致（避免「每 token 0.0000002」这种没法核对的小数）；
- **货币符号由管理员自定**（美元 / 人民币 / 积分都行），网关只做算术，不掺汇率；
- `CacheHitPer1M` 是 `*float64`：`nil` = 命中按输入价（等于是没有缓存折扣），`0` = 缓存免费；
- 上游没报缓存观测时 `hit = 0`（全额按输入价）——宁可多算一点，也不要凭空给出不存在的折扣；
- 上游偶发 `hit > prompt` 的脏数据 → 钳到 `prompt`，账单不会变成负数。

---

## 5. 数据落盘与兼容

- 价目表与账目都写在 `apikeys.json`（`0600`，tmp+rename 原子写），**与上一版同一份文件**；
- 旧文件里没有 `price_rules` / `usage` 等字段 → 反序列化为零值，即「不计费、无明细行」，**无需迁移**；
  升级后第一次成功请求就会开始按模型记账，金额为 0；
- 上一条同样适用于**正在使用中的密钥**：它们不会因为本次升级而多出任何行为。

---

## 6. 面板侧交互

### 签发 / 编辑

「密钥」页右上角签发 → 「计费规则」区（默认空表 + 「未定价：这把密钥只统计请求数与 Token，
金额恒为 0」提示）→「+ 添加规则」逐行填 模型 / 输入 / 输出 / 缓存命中 / 每请求。
编辑既有密钥时规则会回填，标题变为「编辑临时密钥」、按钮变为「保存」。

### 列表「金额」列

| 显示 | 含义 |
|---|---|
| `不计费` | 没有配任何规则 |
| `12.5` + `上游 3` + `cn:glm-5.2, deepseek* +1` | 自定价累计金额 / 上游实扣（观测到时才有）/ 规则摘要（前两条 + 剩余条数，悬停看全量） |

### 「明细」弹层

按模型一行：请求 / 输入 / 输出 / 缓存命中 / **缓存率**（`hit / (hit + miss)`，上游没报过缓存时
显示 `—`）/ 金额（未定价的行显示「不计费」）。底部合计只算有规则覆盖的模型，并注明「不含未定价的模型」。

---

## 7. API 契约

### 签发（`POST /panel/api/apikeys`）

```json
{
  "name": "张三",
  "ttl_hours": 24,
  "models": ["cn:deepseek*"],
  "note": "外包",
  "price_rules": [
    {"model": "cn:deepseek-v4.1-flash", "prompt_per_1m": 0.14, "completion_per_1m": 0.28, "cache_hit_per_1m": 0.014},
    {"model": "", "per_request": 0.01}
  ]
}
```

`price_rules` 省略或 `[]` = 不计费。

### 更新（`POST /panel/api/apikeys/{id}/update`）

| 传值 | 效果 |
|---|---|
| 不传 / `null` | **不改**价目表 |
| `[]` | 清空（改为不计费） |
| `[{...}]` | 整体替换 |

### 明细（`GET /panel/api/apikeys/{id}/usage`）

```json
{"models":[
  {"model":"cn:deepseek-v4.1-flash","requests":120,"prompt_tokens":90000,"completion_tokens":30000,
   "total_tokens":120000,"cache_hit_tokens":60000,"cache_miss_tokens":30000,
   "billed_credit":0.042,"billed":true},
  {"model":"cn:glm-5.2","requests":3,"prompt_tokens":1200,"completion_tokens":800,
   "total_tokens":2000,"billed_credit":0}
]}
```

未知 id → 404；`TempKeys` 未注入 → 501；未鉴权 → 401。

---

## 8. 边界与「本期不做」

- ~~**不做配额 / 不拦截**~~ → **已补充**：后续提交加了「余额上限」（`internal/apikeys/quota.go`）：`credit_limit` > 0 且累计金额用尽 → 网关侧 402 `insufficient_quota`（详见 [`REVIEW_TEMP_SK_QUOTA.md`](REVIEW_TEMP_SK_QUOTA.md) 与 README「余额上限（配额，可选）」）。仍**不做** QPS / 并发 / 每日 token 上限。
- **不做预付式结算**：没有「预付款余额、扣减、退款」，也没有账单导出（CSV / PDF）。「充值」实现为**调高上限**（`Store.TopUp` / `POST apikeys/{id}/topup`），已消费额不动。
- **不做按次 / 按天 / 按月封顶**：只有 `PerRequest` 这一种固定费，没有阶梯价、没有分时段价。
- **不做汇率与货币单位**：网关不知道 `1.0` 是美元还是积分，也从不做换算。
- **不做计费对账回填**：升级前的历史请求**没有**按模型明细（那部分数据本来就没记），金额从升级后开始累计。
- **`(unknown)` 行**：`Touch` 旧接口（无模型信息）产生的行会记为 `realm:(unknown)`，金额恒 0。正常网关链路不会走到它。
- **多实例不共享账目**：与上一版一样，密钥表是「本进程内存 + 单文件」，多副本各记各的。

---

## 9. 验证

Go 工具链 go1.27.2 windows/amd64，Node v18.20.8，以下检查**全部实际执行**：

| 检查 | 结果 |
|---|---|
| `go build ./...` | exit 0 |
| `go vet ./...` | exit 0 |
| `gofmt -l`（本次涉及的 10 个 Go 文件） | 无输出 |
| `node --check internal/panel/app.js` | 通过 |
| `go test ./... -count=1` | **全绿**（20 个包 ok / 5 个无测试文件） |

`go test -race` 本机仍跑不了（Windows 下需要 cgo + gcc，本机无 C 工具链），建议 Linux CI 补一次
`CGO_ENABLED=1 go test -race ./internal/apikeys ./internal/server ./internal/panel`。

### 新增 / 修改的测试

| 文件 | 用例 |
|---|---|
| `internal/apikeys/billing_test.go`（新增） | 11 个（见 §2） |
| `internal/server/apiauth_test.go` | 新增 `TestTempKeyChatBillingByModel`（端到端：命中规则计费、未命中只计用量）、`TestTempKeyChatBillingFallbackRule`（兜底不抢具体规则）、`TestTempKeyBillingSkipsFailedRequest`（5xx 不计费不计次）；`TestTempKeyAuthAllowsChat` 增加「用量行 + 未计费」断言 |
| `internal/panel/apikeys_test.go` | 新增 `TestAPIKeysPriceRules`（签发带规则 / 列表透出 / update 的「缺省=不改、[]=清空」/ 负价归零）、`TestAPIKeyUsageEndpoint`（倒序 / 404 / 501） |
| `internal/panel/frontend_test.go` | 新增 `TestAppJSAkRuleEditor`（真跑 node：整行空白丢弃 / 缓存 nil vs 0 / 负数归零 / 空表提示 / 金额列 / 规则摘要）、`TestIndexAKTableColumnCount`（表头列数 ≡ `colspan`） |

### 过程中修掉的三个测试问题（都是本次引入，已修）

1. **`TestAppJSAkRuleEditor` 的 node 脚本语法错误**：Go 反引号原始字符串里本该写 `'\n'`
   的地方被写成了**真实换行**，node 直接 `SyntaxError: Invalid or unexpected token`。
   改成 `region + '\n' + '...'`（原始字符串里 `\n` 原样保留，JS 侧正好当转义用）。
2. **`TestAppJSAkRuleEditor` 漏了「空表提示」的触发**：`akCollectRules` 只读不写 DOM，不会
   调 `akRulesSync`，于是 `#akRulesEmpty.hidden` 一直停在初始值 → 断言恒假。补一行显式
   `rows.length = 0; ctx.akRulesSync();` 并把这个函数也挂到 vm 上下文里。
3. **`TestIndexAKTableColumnCount` 的列数统计方法有 bug**：`strings.Count(thead, "<th")` 把
   `<thead>` 标签**自己**也算成一列（11 ≠ 10）。改成按标签边界匹配 `<th[\s>]`。

> 第 2、3 条的共性是「测试盯着的东西比它想盯的多一点」——一个看错了对象，一个看多了对象。
> 它们都不影响运行时代码，但会让后来人浪费时间怀疑实现。

---

## 10. 改动文件清单

| 文件 | 类型 | 说明 |
|---|---|---|
| `internal/apikeys/billing.go` | 新增 321 行 | 规则 / 计费 / 按模型累计 / 明细读取 |
| `internal/apikeys/billing_test.go` | 新增 368 行 | 11 个口径用例 |
| `internal/apikeys/apikeys.go` | 改 | `Key` 新字段、`CreateWithRules`、`AllowsModel` 复用匹配函数、`Touch` 委托 `Record` |
| `internal/server/apiauth.go` | 改 | `touchTempKey` 收完整 delta、新增 `tempKeyDelta` |
| `internal/server/handler.go` | 改 | defer 传 realm + 上游裸模型名 + token/缓存/额度 |
| `internal/server/apiauth_test.go` | 改 | +3 用例、原有断言加强 |
| `internal/panel/apikeys.go` | 改 | 视图透出、签发/更新接收 `price_rules`、新增 `apiKeyUsage` |
| `internal/panel/panel.go` | 改 | +1 路由 |
| `internal/panel/apikeys_test.go` | 改 | +2 用例 |
| `internal/panel/index.html` | 改 | 金额列、规则编辑器 CSS/骨架、明细弹层 |
| `internal/panel/app.js` | 改 +165 行 | 规则编辑 / 金额列 / 明细弹层 |
| `internal/panel/frontend_test.go` | 改 | +2 用例（node 真跑 + 列数一致性） |
| `README.md` | 改 | 功能表、临时 SK 小节、面板 API 表 |
| `cmd/server/main.go` | 改 | `appVersion` → `1.15.0-panel` |
