# /review 设计

> **Status**: 已落地(单一 dispatcher + 两种 Runner + ocr 路径按 rule group 拆多 job 并发 + simplify 作为并行 group + 每 group 走 agent session 路径)。所有 bridge 走 `agent.ReviewDispatch` 统一入口——`OcrAvailable() ? ReviewWithOcr : ReviewWithPrompt`。**Agent 自带 review 子命令(`claude -p code-review` / `codex review` / `cursor-agent -p /review-bugbot`)不再走 `Starter.Review` 特殊路径**,用户直接在 chat 发 slash command,nightme 透传给底层 agent。**§2.5 多 job 并发机制已实现**(`internal/agent/aggregate_sink.go` + `review_with_ocr.go::delegateReviewMultiJob`,详见 §2.5.7 实现索引)
> **Scope**: `/review` slash 命令的架构、分流、数据流、生命周期与边界
> **读者**: 参与 command / agent / bridge / chatsession 任一层,或想理解 review 设计意图的工程师
> **Related docs**:
>
> - [feat/F-review.md](./feat/F-review.md) — v9 原始设计稿(fallback pattern、flag 取舍、多 reviewer 并行风险评估)
> - [feat/F-review-ocr-fusion.md](./feat/F-review-ocr-fusion.md) — ocr 委托模式融合的可行性论证、落地计划、风险与待验证项
> - [flow/three-layer-sync.md](./flow/three-layer-sync.md) — ChatSession → AgentSession → Conversation 三层(`/review` 跑在这之上)

---

## 1. 设计目标

让用户在任意 IM chat 里发 `/review`,对当前 workspace 的代码变更做一次 code review,findings 回到**同一 chat**,主 agent 在同一轮对照当前工作区核实并修好该修的项。review 在**隔离的 agent session**里跑(独立进程 / 独立 session,独立 context 窗口),不污染主 chat 上下文;支持**多 reviewer 并行**(`--agent`),findings 汇聚到同一 chat。

### 1.1 核心不变量

| # | 不变量 | 违反后果 |
| --- | --- | --- |
| 1 | `/review` 全异步:Handle 立即返回,goroutine 跑 review | dispatch worker / readpump 阻塞,chat 卡死 |
| 2 | review 走 agent session 路径(独立进程 / 独立 session),独立 context 窗口 | 主 chat 上下文被 review 推理污染(可烧数万 token) |
| 3 | review session 的 ctx 派生自 chat session ctx,`/close` 自动取消 | orphan review 进程 / session 残留 |
| 4 | findings **单路分发**:交付时合并全文排进 chat 的消息队列,成为 agent 会话的一个回合;channel 上 findings 原文只出现一次(thread 里每组一条;`/think` 关着时由主 agent 的回答带出),card 上是 verdict 行与其下的 severity 分组 digest(路径 + 分类) | 主 agent 看不到 findings,或用户在 chat 里读三遍同样的 findings |
| 5 | `--agent` **不切 AS**(不同 reviewer,同一 chat) | 切 AS 副作用太大,破坏"多 reviewer 汇聚"工作流 |
| 6 | 交付那一轮要求主 agent 对照当前工作区核实 findings,修好该修的项并跑相关检查;不 commit、不 push;reviewer 自己不改代码 | 主 agent 只核对不修,或把误报也改掉 |
| 7 | **二选一**:`OcrAvailable() ? ReviewWithOcr : ReviewWithPrompt`,所有 bridge 走 `agent.ReviewDispatch` 同一入口 | review 行为跨 agent 不一致,或不同环境不可复现 |
| 8 | ocr 始终是被调用的**外部工具**(类 git),不进 agent 注册表 | 把狭义 agent 当 bridge,扭曲 bridge 语义 |
| 9 | 大 changeset 按 ocr rule group 拆多 job,**每 job 独立 session / 独立 context**,不累积 | 单 context 塞全量 diff 爆窗口,或同进程多轮累积爆 |
| 10 | 多 job **自动并发**(sem 上限),merge 后一次返回 | 顺序跑 N job 慢;无上限并发爆 token / 撞 API rate |
| 11 | 多 job 时,**上层只看到一个 review lifecycle**(单 Ready / 单 Result) | chat channel 看到 N 个 ready / N 个 result,StatusBar 翻转混乱 |
| 12 | per-job 内的 ToolStart 必须**等配对 ToolEnd 才转发**,Start/End 在外层 wire 上**连续** | 半截 tool 调用外发,chat 渲染混乱 |
| 13 | 跨 job 的 EventAgentTaskCreate/Update **按 task ID 去重 merge**,同一 ID 多个 job 的最新版本只发一份 | chat checklist 看到 N 份重复 task 条目,数量 = N × tasks |
| 14 | `--continue` **只续跑失败的 group**,已完成的 group 不再问一遍 | 重复的 findings 混进输出 |
| 15 | 每个 group 的 findings **整组一次性交付**(think kind,一条回复一个 group,正文前带 `[N]` 编号);thinking 仍按组攒批(2 KiB / 2 秒)边跑边流 | chat 里几百条碎片,sink 缓冲与 channel 的 PATCH 频率扛不住,findings 被丢;多组并发时碎片互相穿插,读者跟不住任何一组 |
| 16 | 每个 group 有自己的**静默阈值**(默认 30m):窗口内没有心跳的 group 先被**探一次桥**,桥不应答才被单独关掉并记成超时,别的 group 不受影响;超时不吃掉这个 group 的恢复机会 | 一个卡死的 subagent 把整个 review 拖死:findings 永远不来,group 也不会被记成 failed,`--continue` 无从捡起 |
| 17 | review **要么整份交付要么不交付**:所有 group 都成功才交给 agent + 出 findings 表;上下文变了也不交付 | 残缺的 review 读起来像完整的一份,agent 按完整 review 作答 |
| 18 | review 记录带**上下文键**(工作区 + agent 侧 session id),对不上就作废;新一轮的 `/review` 放弃记录里失败的 group | 换了对话或工作区还续跑旧 review,组数跨轮只增不减,失败块点名用户没见过的组 |
| 19 | `--submit` **放弃失败的 group、交付成功的 group**:被放弃的 group 永久离开记录,成功的 group 的 findings 照常交付 | 一轮 review 因为一个配额耗尽的组整体烂在记录里,用户只能重跑整轮 fan-out |

### 1.2 边界

- **是**:对"当前分支 vs 默认分支"(PR 模式)的代码变更做 review,产出 findings 文本回 chat;主 agent 在收到 findings 的同一轮对照当前工作区核实,修好该修的项。
- **不是**:不开 `--fix` / `--post`(`/review` 交付时就要求主 agent 核实并修复,不另开一条修复命令);不限定文件 / base(只认 `--agent` / `--global` / `--unset` / `--continue` / `--submit` / `--abort` / `--timeout` 七个 flag,短写 `-a` / `-g` / `-c` / `-s` / `-t`,不收位置参数);不当 CI gating;reviewer 自己不改代码,也不 commit、不 push。

---

## 2. 整体架构:统一 dispatcher + 两种 Runner

review 由所有 bridge 统一走 `agent.ReviewDispatch`(单一入口):`OcrAvailable() ? ReviewWithOcr : ReviewWithPrompt`。两个 Runner 都 fan-out 出 ocr/builtin 主 group,外加 changeset 有代码文件时的 simplify group,走同一个 `delegateReviewMultiJob`。详见 §2.6。

agent 包不再区分 "native / mixed / delegate" 桥——每条桥的 `Starter.Review` 都是同一行 `return agent.ReviewDispatch(ctx, s, cfg, opts...)`。Agent 自带的 review 子命令(`claude -p code-review` / `codex review` / `cursor-agent -p /review-bugbot`)用户直接在 chat 发 slash command,nightme 透传给底层 agent——不再通过 `Starter.Review` 特殊路径触发。

```text
/review [-a|--agent <name>] [-g|--global] [--unset] [-c|--continue] [-s|--submit] [--abort] [-t|--timeout <dur>]
   │  解析 flags(共享 lexer),选定 runner;runner ≠ 当前 AS 时,findings 仍回当前 AS
   │  -g / --global:把 runner 落成全局 `review.agent`(~/.nightme/config.yaml)
   │  --unset:删掉全局 `review.agent`,不跑 review
   │  -c / --continue:续跑本 chat 上一次 review 未完成的 group(见 §2.7);
   │                  与 -g / --unset 互斥;带 -a 是接管(换 agent 重跑那几组)
   │  -s / --submit:放弃失败的 group、交付成功的 group(见 §2.11);
   │                 与 -c / --abort / -a / -g / --unset / -t 互斥
   │  --abort:停掉本 chat 正在跑的 review(或续跑)(见 §2.8);
   │          与 -a / -g / --unset / -c 互斥
   │  -t / --timeout:<dur> 定每个 group 的静默阈值(见 §2.9);
   │                  与 --abort / --unset 互斥
   ▼
Starter.Review(所有 bridge 都是同一行)
   │
   └─ agent.ReviewDispatch(ctx, s, cfg, opts...)
          │
          ├─ OcrAvailable() YES → ReviewWithOcr
          │     ├─ pre := precomputeReviewWithOcr(workspace)
          │     │     gitbase → base(+ 必要时 repair origin/HEAD)+ merge-base
          │     │     ocr delegate preview → reviewable + excluded + mergeBase
          │     │     ocr delegate rule    → ocrGroups (N per-pattern)
          │     │     git                 → staged/unstaged(无条件收集)
          │     ├─ groups = reviewGroups(pre)(ocr/builtin groups + 有代码文件才有 simplify group)
          │     └─ delegateReviewMultiJob(sem cap 4,每 group 一个 session turn,eventAggregator,mergeRunResults)
          │
          └─ OcrAvailable() NO  → ReviewWithPrompt
                ├─ pre := precomputeReviewWithBuiltin(workspace)
                │     gitbase → base(+ 必要时 repair origin/HEAD)+ merge-base
                │     Go → 3 个 git 来源 + 合成 1 个 builtin group
                ├─ groups = reviewGroups(pre)(同上)
                └─ delegateReviewMultiJob(同上)

pty / bash → ErrReviewNotSupported → 友好提示("不是 coding agent")
```

### 两个 precompute 函数,产物 shape 一致

`precomputeReviewWithOcr` 和 `precomputeReviewWithBuiltin` 两条路径共用一个 `reviewContext` shape,fan-out machinery 不知道也不关心是哪条路径产出的:

```text
ReviewWithOcr                          ReviewWithPrompt
    ↓                                       ↓
precomputeReviewWithOcr                precomputeReviewWithBuiltin
    ├─ gitbase.Resolve → base            ├─ gitbase.Resolve → base
    │   (+ repair origin/HEAD)            │   (+ repair origin/HEAD)
    ├─ git: merge-base                    ├─ git: merge-base
    ├─ ocr delegate preview               ├─ Go: 3 个 git 来源 → reviewable
    │   → reviewable (ocr FileFilter)     │   → reviewable (Go isReviewablePath)
    │   → excluded (with reasons)         │
    ├─ ocr delegate rule                  ├─ synthesize 1 个 builtin group
    │   → ocrGroups (N groups, per-pattern) │   → ocrGroups = [{patternBuiltin, BuiltinPrompt}]
    ↓                                       ↓
    reviewContext (same shape)              reviewContext (same shape)
    ↓                                       ↓
    groups = reviewGroups(pre)(ocr/builtin groups + 有代码文件才有 simplify group)
    ↓
    delegateReviewMultiJob → fan-out
```

diff 不在 precompute 阶段算——每个 rule group 在组装 prompt 时自己切自己的 diff(`git diff -- <files...>`),那时才知道该 group 的字节预算怎么分(见 §2.4)。

**base 分支怎么来**:`internal/gitbase.Resolve` 是唯一的判定点,两条 precompute 路径都走它。阶梯:

1. `git symbolic-ref refs/remotes/origin/HEAD` —— 离线,不写任何东西。这个 ref 由 `git clone` / `git remote set-head` 建,有的 git 版本 `git fetch` 也会建 —— 所以不能假定它在。
2. 仓库没有 `origin` remote → 没有 base。工作区(工作树)就是全部 scope,这不算错误。
3. `git ls-remote --symref origin HEAD` 问远端的默认分支(`git remote show origin` 的 `HEAD branch:` 是 fallback)。查询有 20s 预算(`gitbase.Options.QueryTimeout`)。
4. 拿到了远端的权威默认分支、且本地 `refs/remotes/origin/<branch>` 存在 → 补写缺失的 `refs/remotes/origin/HEAD`,之后的解析就都走第 1 步(离线)。补写只写这一个 ref,永不覆盖已有的 `origin/HEAD`,写失败不影响已知的 base。

只有第 3 步能问出分支、第 4 步又写不进去时,base 才是"未知的"。未知 ≠ 空 diff:仓库有 `origin` remote 但 base 定不下来时,review 报 `agent.ErrBaseUnknown`,明确告诉用户"committed diff 没有被 review",而不是谎称"没有 diff 可 review"。

**字段对照**:

| 字段 | ocr 路径 | Go 路径 |
|---|---|---|
| `reviewable` | ocr FileFilter(精度高);ocr preview 失败时退回 Go 3 个 git 来源 | Go 3 个 git 来源(committed/staged/unstaged)+ `isReviewablePath`(启发式) |
| `excluded` | ocr 提供的排除原因列表 | nil(Go 端不跟踪 excluded)|
| `ocrGroups` | N 个(每 pattern 一组,Rule 是 ocr rule doc);ocr 没给出 rule 时退回 1 个 builtin group| 1 个 builtin group(Pattern=patternBuiltin, Rule=BuiltinPrompt)|
| merge-base | 都有(同)| 都有(同)|

`reviewable` 的 staged / unstaged 两个来源**无条件**收集 —— 只有 committed 那一腿依赖 base。base 定不下来时,工作区里的未提交改动仍会被收集;但 review 不会拿它们冒充完整 diff:仓库有 origin remote 就报 `ErrBaseUnknown`。

git 不跟踪的文件(未 tracked)**不在 review 的 scope 里**:它们没有基线,`git diff -- <file>` 全空,review 只能点名、无法判断。两条路径都不收集它们,prompt 里也不出现它们的名字。

**降级矩阵**:

| 情况 | 行为 |
|---|---|
| 仓库有 `refs/remotes/origin/HEAD` | 离线解析 base;不碰远端;不写任何东西 |
| 仓库缺 `origin/HEAD`,但 `origin` 够得着 | 从远端学到默认分支;补写 `refs/remotes/origin/HEAD`;review 的前言里说明这次修复 |
| 仓库缺 `origin/HEAD`,`origin` 够不着 | `agent.ErrBaseUnknown`;不起 review turn;committed diff 明确报"没 review";提示 `git -C <ws> remote set-head origin -a` |
| 仓库有 `origin` remote,但本地缺 `refs/remotes/origin/<branch>` | `agent.ErrBaseUnknown`;不写 ref;提示 `git -C <ws> fetch origin` |
| 仓库根本没有 remote | 不是错误:scope 就是工作区(staged/unstaged);工作区干净 → `ErrNoDiff` |
| 远端查到了,但补写 `origin/HEAD` 失败 | base 仍然已知,review 照跑;不 announce |
| `ocr delegate preview` 失败(base 已知) | Go 端枚举兜底给文件清单,builtin rubric 接手,不会退化成"没有 diff" |
| 工作区只有未 tracked 文件 | 不在 scope 里 → 没有 reviewable 文件 → `ErrNoDiff` |
| changeset 里没有代码文件(只有文档等) | builtin / ocr group 照跑(scope 不变);simplify group 不创建 |
| 工作区不是 git 仓库 | 没有文件可收集 → `ErrNoDiff` |

`ReviewWithOcr` 调 `precomputeReviewWithOcr`,`ReviewWithPrompt` 调 `precomputeReviewWithBuiltin`。两个 Runner 函数返回值都是 `RunResult`,行为形状一致。`agent.ReviewDispatch` 按 `OcrAvailable()` 选择调用哪个 Runner —— 路由决策集中在这一个 helper,不在任何 Runner 的内部职责里。




### 2.2 ocr 路径(ocr 已装,`ReviewWithOcr`)

ocr CLI 已装,`agent.ReviewDispatch` 走 `ReviewWithOcr`。用 alibaba open-code-review 的**委托模式**:ocr 只做确定性工程(文件选择 + 规则匹配),**LLM-free**;host agent(我们选定的 bridge)用自己 LLM 跑 review。

ocr 两个子命令职责分明(**分组依据来自 rule,不是 preview**):

- `ocr delegate preview` → **扁平**文件清单 + merge_base(commit hash,可解析)+ 排除原因(**不分组**)
- `ocr delegate rule` → **groups**(按 rule content 分组,如 `**/*.go` 一组、`**/*.ts` 一组,每组带该组专属规则)

按 rule 的 groups 拆 jobs:每组 = 一组共享同一规则的文件 + 该组 per-file diff + 该组 rule。同组文件规则上下文一致,放一个 job review 最优。

**收益**:ocr 的精确文件选择 + 规则降噪 + 覆盖率约束,治"漏文件 / 偷懒 / 规则噪声";LLM 走现有 agent;ocr 不配 LLM、无双配置。

**ocr 挂了怎么办**:`ocr delegate preview` 失败时,文件清单退回 Go 端枚举(3 个 git 来源),规则退回 `BuiltinPrompt` —— ocr 失败不再读成"没有 diff"。未 tracked 的文件不在 scope 里(没有基线就没有 diff,review 只能点名):两条路径都不收集它们,prompt 里也不出现它们的名字。

**边界**:委托模式下定位 / 反思由 host agent 自己做,**拿不到** ocr 的行级定位 / 反思精度(那是端到端 `ocr review` 的领域,不在 v1 默认路径)。

#### 2.2.1 ocr 上游源 / 本地镜像 / 规则集确认

ocr = alibaba 的 [open-code-review](https://github.com/alibaba/open-code-review)(Apache-2.0,NPM 包 `@alibaba-group/open-code-review`,委托模式 SKILL = `skills/open-code-review-delegate/SKILL.md`)。**外部 CLI**(类 `git`),不进 agent 注册表,不绑 LLM。

为了 (a) 离线审 SKILL / 看实现 / diff 版本,(b) 给 reviewer agent 提供可读的"我在跟哪个上游交互"锚点,本地维护一个浅 clone 镜像:

| 项 | 值 |
| --- | --- |
| 本地路径 | `~/code/geax/github.com/cnlangzi/open-code-review/`(与 `nightme.nightme/`、`seowatson/` 等外部 dep 镜像同款位置) |
| clone 方式 | `git clone --depth=1 https://github.com/alibaba/open-code-review.git`(浅 clone,只保留 HEAD,够查 SKILL / 命令实现 / 当前 tag) |
| 当前 pinned | `v1.9.10` / `66120291271b2e605e420e9f11fbd6448f06163f`(2026-08-24 确认;升级前先看 `open-code-review/cmd/opencodereview/delegate_cmd.go`(open-code-review 仓库) 与 `skills/open-code-review-delegate/SKILL.md` 是否改 schema) |
| 委托入口(对应 nightme 引用) | `open-code-review/cmd/opencodereview/delegate_cmd.go`(open-code-review 仓库)(nightme 的 `internal/agent/review_with_ocr.go` 注释路径直接对得上) |

**`ocr` 子命令全清单**(以本地镜像当前 HEAD 为准,完整列表见 README):

- `ocr config provider` / `ocr config model` —— 配 LLM(委托模式不需要)
- `ocr review [--from/--to/--commit/--resume]` —— 端到端 review(含 LLM,nightme 不走)
- `ocr scan [--path/--resume]` —— 全文件扫描(无 git 历史,nightme 不走)
- **`ocr delegate preview`** —— ocr 路径第一步:扁平文件清单 + merge_base + 排除原因
- **`ocr delegate rule <files...>`** —— ocr 路径第二步:按 rule content 分组的 rules(触发多 job 拆分的依据)
- `ocr session list` —— 会话管理(端到端路径用)

**规则集确认(2026-08-24)**:官方内置多语言规则集以 **NPE / 线程安全 / XSS / SQL 注入** 四类为锚点,**未提供 `simplify` / `simpily` 类规则**。`open-code-review/internal/config/rules/rule_docs/*.md`(open-code-review 仓库) 全量 grep `simplify` 仅命中 `kotlin.md` 一处,且为英文单词用法(`Use = to simplify single-expression functions`,Kotlin 语法建议),非规则类别。结论:**如果 nightme 想要 simplify 行为,需要 host agent 自己出 prompt,不来自 ocr** —— 这是 v1 默认路径,符合 §2.2 "边界"。

### 2.3 Go 复刻的 builtin 路径(ocr 未装,`ReviewWithPrompt`)

ocr CLI 未装,`agent.ReviewDispatch` 走 `ReviewWithPrompt`。`precomputeReviewWithBuiltin` 用 3 个 git 来源 + `isReviewablePath` 启发式收集 reviewable,合成 1 个 `patternBuiltin` 的 ocrGroup(Rule = `BuiltinPrompt` const,跟 ocr 路径的 N 个 per-pattern ocrGroup 等价)。**仍然 fan-out 出 builtin group,外加 changeset 有代码文件时的 simplify group** —— 跟 ocr 路径走同一条 `delegateReviewMultiJob` 路径,只是 file-list 精度低一档。

base 分支由 `internal/gitbase.Resolve` 判定(见 §2 的"base 分支怎么来"):两条 precompute 路径共用同一个解析器,`/review` 缺 `refs/remotes/origin/HEAD` 时自己补写。

workspace 为空 / precompute 全失败时,没有 reviewable 文件 → `ErrNoDiff`,不起 session。**零外部依赖,零回归**。

### 2.4 prompt 工程(对 ocr / builtin 路径通用)

参考 ocr 的"确定性工程"思想,把原本烤进静态 prompt 里的几项挪到 Go 侧**硬约束**(纯工程,不依赖 LLM):

1. **Go 侧预计算 diff** —— 治 agent 偷懒 / 漏文件
2. **文件清单 + 排除** —— `isReviewablePath` 启发式(generated / testdata / vendor 等)
3. **只 review 有 diff 的文件** —— 未 tracked 的文件没有基线,`git diff <file>` 全空;把它们列进文件清单会让 LLM 看到文件名却没有内容,违反 coverage mandate,所以它们整个不在 scope 里(不收集、不点名)
4. **覆盖率硬约束** —— 每文件 reviewed 或 skipped-with-reason
5. **输出 schema** —— path / content / start_line / end_line / category(`bug|security|performance|maintainability|test|style|documentation|other`)/ severity(`critical|high|medium|low`),结构化便于 fix 定位
6. **规则匹配** —— ocr 路径用 `ocr delegate rule` 返回的 ocrGroups(每个 pattern 一组);builtin 路径用 `precomputeReviewWithBuiltin` 合成的一个 builtinGroup(全部文件 + BuiltinPrompt)。两者**形状一致**,fan-out 不区分
7. **per-group 字节预算** —— `groupDiffBudgetBytes = 1048576`(1 MiB)兜底,一个 rule group 的三段 diff 共享这个预算;超预算的段按行边界截断,并提示"read directly"
8. **simplify group 只看代码文件** —— 代码文件按白名单判定(扩展名表 + 文件名表);没有代码文件的 changeset 不起 simplify group(见 §2.6)

**diff 预算(per group)**:

- 一个 rule group 的 committed / staged / unstaged 三段 diff 共享 `groupDiffBudgetBytes = 1048576`(1 MiB)预算——约 30% 的 1M token context,余下留给系统 prompt、tool schema、文件清单、agent 输出,以及 agent 被截断后自己去读文件的开销。
- 预算按各段未截断的大小切分(fair-share):预算像水位一样上涨,每段取 `min(自身大小, 水位)`;比水位小的段保留完整内容,余量让给还差额的段——单段过大不会饿死小段。各段配额之和 ≤ 预算。
- 超配额的段按**行边界**截断(不切半行),段尾追加 `…(diff truncated: N bytes dropped; read the affected files directly for full context)…`。
- 放得下内容、放不下 marker 时,段内容退化为 marker 本身——agent 仍知道这段被截断、该去读哪些文件;配额小到连 marker 都放不下时,整段省略。
- 被截断的 group 记一条 Info 日志:group pattern / 预算 / 实际 payload 字节数 / 丢弃字节数。

**关键收敛**:1–5 项是纯 Go 工程,两档都做;第 6 项规则匹配是 ocr / builtin 路径的差异点(ocr 拿多 pattern groups,builtin 拿 Go 合成的一个 builtinGroup);第 7 项防单 group 的 prompt 膨胀;第 8 项收窄 simplify group 的 scope。ocr 在与不在的区别收敛到"规则匹配"一项的精度(ocr FileFilter vs Go 启发式)。

`BuiltinPrompt` 本身不再携带 simplify 规则(原 `StandardPrompt` 里有这条 bullet,已删)—— simplify 作为独立并行 group 跑(`simplifyPrompt` const,小写未导出),不再在 BuiltinPrompt 里冗余出现。severity 词汇统一为 `critical/high/medium/low`,跟 `assembleGroupPrompt` 的 output schema 一致 —— 不再有 `blocker/major/minor/nit` 与 `critical/high/medium/low` 跨 group 冲突。

---

## 2.5 多 job 并发机制(大 changeset)

ocr 路径按 ocr rule groups 拆多 job 时,核心是**每 job 独立 agent session / 独立 context + 自动并发 + merge**。

**传输层:prompt 走 session pipe,不走 argv**

每个 rule group 的 prompt 通过 agent 的 **session 路径**投递(`agent.RunSession`:Start → SendBlocks → drain → Close)。prompt 写进 agent 的**协议管道**(stdio / JSON-RPC / ACP),管道没有长度上限,group prompt 多大都能送达 —— 如果 prompt 是 argv 元素,Linux 单个 argv 字符串上限 131072 字节(32 × PAGE_SIZE),Windows 整条命令行上限 32767 字符,超了直接 spawn 失败(`argument list too long`)。

所以 review 的隔离单位是**一个 group 一个 session**(独立进程 / 独立 session id),一个 group 跑**一轮**:prompt 一次性送达,agent 的回答即该 group 的终态事件。

session 路径的 turn 结束信号有两种,`agent.DrainSession` 两种都接(先到先算):

| 终态事件 | 走这条路的 bridge | 正文来源 |
| --- | --- | --- |
| `EventAgentResult` | claudecode / dsh / omp / pi | 累积的 `EventAgentText` + `Result.Text` |
| `EventAgentDone{Reason: "settled"}` | codex / acp 系(opencode / copilot / cursor / mcode / kiro) | 累积的 `EventAgentText` |

正文可能分两截到:bridge 在 turn 过程中以 `EventAgentText` 流出已说出的部分,结束时把还压着的尾巴放在终态事件上(claudecode / codex 的终态事件不带正文,正文全在 text 事件里)。drain 把两截按顺序拼成完整回答。

**可选能力 `agent.TurnText`**:bridge driver 如果实现了 `TurnText() string`,drain 优先取它给出的**原样正文**,只有它为空时才回退到上面那条"事件流拼装"。acp bridge 实现了这个能力 —— 它按句 flush 自己的正文缓冲,每个 flush 的块都被 trim,落在 flush 边界上的段落空行就没了;driver 另外维护一份 per-turn 的原文累加器,one-shot drain 取它,PR body 的空行因此不丢。其余 bridge 不实现:它们的流式拼装本来就无损。

下列情况算**失败**(该 group 标 failed,其余 group 的 findings 照常汇入):

- turn 结束但没有终态事件(事件流先关)。
- 终态事件不是上述两种(例如 `Done{Reason: "interrupted"}` 的中止 turn、或进程退出)——session 在 turn 之后仍然活着,继续等下去只会等到调用方的 deadline。
- turn 结束但没有正文(空回答)——drain 拒绝空回答。

review 路径没有交互用户,drain 遇到 `EventAgentPermission` 时用**第一个选项**自动放行("Allow once" 或问题首个标签),不等用户。

### 2.5.1 为什么拆 job(防大 changeset 爆)

单个 session turn 塞全量 diff,大 PR(几十文件、几千行)会撞 host agent 的 context 窗口,review 静默降级(丢 findings / 丢文件)。按 rule group 拆:每 job 只含本组 diff,**独立 context**(fresh session,不累积),从根上防爆。这是 ocr 端到端 smart bundling 的 **code-driven 等价**——用 ocr 的 rule groups 做分组边界,各 job 的 session 各自独立。

### 2.5.2 触发条件(自动)

两条 Runner 路径在有 reviewable 文件时**总是 fan-out**(v14 起,builtin / ocr group 一定在)。simplify group 只在 changeset 有代码文件时追加(见 §2.6)。具体 fan-out 数:

| 情况 | fan-out groups | goroutine 数 |
| --- | --- | --- |
| ocr 在 + N 个 ocr group + 有代码文件 | N + 1(N 个 ocrGroup + 1 个 simplifyGroup) | N + 1 |
| ocr 在 + N 个 ocr group + 无代码文件 | N | N |
| ocr 在 + ocrGroup 为空(ocr 失败)+ 有代码文件 | 1 + 1(builtinGroup + simplifyGroup) | 2 |
| ocr 不在 + 1 builtinGroup + 有代码文件 | 1 + 1(builtinGroup + simplifyGroup) | 2 |
| ocr 不在 + 1 builtinGroup + 无代码文件 | 1(只有 builtinGroup) | 1 |
| 没有 reviewable 文件(工作区干净) | 0 → `ErrNoDiff`,不起 session | 0 |

无需用户开关——`delegateReviewMultiJob` 自动按 groups 数 spawn goroutine,sem cap 4 限并发。

### 2.5.3 并发控制

- **sem 上限**(如 4):防 N 个 agent session 同时跑爆 token / 撞 API rate。超 sem 的 job 排队等空位。
- **单 job 失败不阻塞**:某组 session turn 失败,其他组仍出结果;merge 时该组标"failed"。
- **ctx 派生**:所有 job 共用 `ReviewWithOcr` / `ReviewWithPrompt` 的 revCtx(chat session ctx 派生,run 本身无 wall-clock 上限)。`/close` → 全部取消。每个 job 另有一个自己的子 ctx + 静默阈值(§2.9):某个 group 卡死只关掉它自己,不影响别的 group。

### 2.5.4 merge(一次返回)+ 每组 findings 解析

各 job 输出**结构化 markdown**(`## Coverage` + `## Findings` schema)。LLM 自己解析——merge 阶段**不做**结构化解析、不按 severity 排序、不做 path 去重、不做 coverage 聚合。原因:

- 各 agent 输出的 schema 实现细节不一致(claude 的 confidence / codex 的 severity group / ocr 的 category enum 等),**结构不稳定**,统一解析器易碎
- 主 agent(消费侧)对 markdown 是 LLM,**自然语言理解足以**接住 findings;结构化字段只是 optional hint
- 降低 merge 路径的复杂度 = 降低 surface area = 减少回归风险

merge 步骤只有两步:

1. **按组标头拼接**:每组 `### Group: pattern X — files: A, B, C` 头 + 该组原文 markdown。失败组标 `### Group: pattern X — failed: <err>`。
2. **一次返回**:一次 fan-out 产出一个合成的 RunResult —— **合并文本只进主 agent 的 session,不发 channel**。交付时它经 `FormatReviewMessage` 排进 chat 的消息队列一次(§2.7):攒了几轮之后交出去的是从 record 重建的同一份文本。channel 上看到的是 plan 行 + thread 里每组一条 findings + verdict 行与其下的 digest(§2.5.5),findings 原文只出现一次。

合并文本的**格式只有一份**:`agent.MergeReviewDocument`(段头、段体、`Reviewed N groups.` 首行都在那里)。fan-out 用它拼这一轮的合并文本;命令层在交付时用同一个函数从 record 里**重建**合并文本(§2.7)—— 一轮跑出来的合并文本与攒了几轮之后交付的合并文本必须同形,两处各写一份格式就会各自腐烂。

一个 group 在合并文本里占**一段**:它最近一次的输出是它当下的话,一定在;更早的输出
只有在带着后面几次没有的 finding 时才跟着进去(只重复 agent 已经听过的话,只会把它的
输入翻倍)。交付之后记录被清空,那些输出不再进去 —— agent 已经读过了。

partial failure 路径:**不**升级为 merge 整体错误,失败组以 inline marker 出现在合并文本里;all-failed 才返回 first error wrapped with agent name。

**每组 findings 解析(与 merge 分离)**:verdict 行要报"多少 findings、按 severity 怎么分布",digest 要列每一条 finding,两者都来自**每组自己的输出**(`agent.ParseReviewFindings`),不来自合并文本 —— 合并文本是写给 LLM 看的自由文本,解析它没有稳定边界。解析器分层读,读到有 findings 的那一层就停:

| 层 | 形态 | 例子 | 来源 |
| --- | --- | --- | --- |
| 1a | 每 finding 一块 | `- path:` / `- start_line:` / `- end_line:` / `- category:` / `- severity:` / `- content:` | ocr delegate rules 的输出 schema |
| 1a | 一行一条 | `- **critical**: <file>:<line> — <issue>` | builtin rubric 的输出格式 |
| 1b | 宽松块形态 | bullet 可有可无、字段名可用别名(`file` / `line` / `level` / `message` …)、`content` 可跨多行 | agent 偏离 prompt 时的写法 |
| 1c | JSON | fenced ` ```json ` 块 / 裸数组 / 带 `findings` 数组的对象;容错尾逗号、单引号、未加引号的 key | agent 用结构化输出时的写法 |
| 2 | schema 重发 | 上面几层都读不出来时,拿该组自己的 session 再问一次,要求按 schema 重发 findings | 只有该组 turn 成功且拿到 session id 才有 |

1b 的宽松块形态有两条护栏:没有 bullet 的 `path:` 行,只有当下一非空行是字段行时才算块的开头,否则那行是散文 —— 一句话里的 "path: …" 不是 finding;带 bullet 的 `path: "…"` 去掉引号照读(而 JSON 的 key 从不带 bullet,所以两者不会打架)。字段别名一行一个义,行内第一个名字赢(`line` 优先于 `start_line`)。

severity 归一到 `critical` / `high` / `medium` / `low` / `unspecified`(`blocking` / `blocker` / `fatal`→critical,`warning` / `major` / `severe`→high,`moderate`→medium,`style` / `suggestion` / `minor` / `nit` / `info`→low,认不出的→unspecified)。"没找到问题"的说法(`No findings.` / `No blockers; …`)算**已解析、零 findings**,不算 unparsed —— 但这句话得**独占一行**:在句子里顺口提一句 "no findings"、别处却真的报了问题,不能被读成"这组什么都没找到"(那会把它的 findings 从计数里抹掉,也会让它错过第 2 层的 schema 重发)。1c 的 JSON 载荷同样得**站在载荷的位置上**:自己一行,或跟在冒号后面,行尾没有别的字 —— 句子里顺口引用的一个配置文件不是 finding。

**认不出形态的组报 unparsed**:它的原文照样走合并流到达 channel,findings 一个都不丢 —— 只是它的计数不进 verdict,verdict 行会标 `⚠️`。schema 重发(第 2 层)只喂计数:合并文档保留该组原文(它是主 agent 的输入,必须承载 agent 真正说过的话),重发那一轮不带 event sink(聚合器按 job 数终态,同一 job 的第二个终态会重复计数),一次 run 里每组最多重发一次。

### 2.5.5 sink 契约:三相状态机 + per-job 配对 + 分组合并流

多 job 时,cmd.go 喂给 `ReviewWithOcr` / `ReviewWithPrompt` 的 outer sink(`outbound.StreamRunOnceToEmitter`)必须**只看到一个 review lifecycle**,不能感知到内部 N 个并发 job。eventAggregator 用三相状态机实现这一契约:

```text
┌─────────────────────────────────────────────────────────────────────┐
│   Phase 1 (buffering)                                                │
│   ─────────────────                                                   │
│   per-job 进来的所有事件进 perJob.initBuffer,**不外发**              │
│   readyCount++; doneCount++(per-job terminalSeen 守卫防重复)         │
│   当 readyCount == expected:                                          │
│     ┌── 锁内 ─────────────────────────────────────────────────────┐  │
│     │  phase = phaseStreaming                                       │  │
│     │  snapshot 各 perJob.initBuffer,清空                          │  │
│     │  构建 synthetic outer Ready(merged metadata,Source="")        │  │
│     └──────────────────────────────────────────────────────────────┘  │
│     ┌── 锁外 ─────────────────────────────────────────────────────┐  │
│     │  outer(synthetic outer Ready)                                 │  │
│     │  replay 各 perJob 的 snapshot → handleStreaming               │  │
│     │    (应用 ToolStart/End 配对、Task 合并 ID 去重等)             │  │
│     └──────────────────────────────────────────────────────────────┘  │
├─────────────────────────────────────────────────────────────────────┤
│   Phase 2 (streaming)                                                 │
│   ───────────────────                                                 │
│   live 事件到达 → handleStreaming 立刻处理:                          │
│     - ToolStart → pendingToolStarts[ID] = ev(**不转发**)            │
│     - ToolEnd   → 查 pendingToolStarts[ID],有则按 Start→End 连续    │
│                   转发两条事件;无则 forward 孤儿 End                  │
│     - TaskCreate/Update → 按 ID dedup 后 forward ONE merged snapshot │
│     - Text → **按组攒批**,组结束时整组交付(think kind,[N] 编号)   │
│     - Thinking → **按组攒批**,攒够或攒久才 flush 一条                │
│     - Permission → forward as-is                                    │
│     - Result/Error → 该组攒下的 findings 一次性交付;终态本身不外发  │
│   当 doneCount == expected:                                           │
│     outer(synthetic outer Result,Source="") → Phase 3               │
├─────────────────────────────────────────────────────────────────────┤
│   Phase 3 (closed)                                                    │
│   ────────────────                                                    │
│   late events 忽略(已发出的 outer lifecycle 已闭合)                  │
└─────────────────────────────────────────────────────────────────────┘
```

**关键设计**:

- **#11 单 outer lifecycle**:上层只看到一次 `outer Ready` 和一次 `outer Result`。N 个 per-job Ready + N 个 per-job Result 在聚合器内消化掉,只在 all-wait 条件满足时各合成一个外发。
- **#12 per-job ToolStart/End 配对**:每个 per-job 一个 `pendingToolStarts map[string]AgentEvent`。ToolStart 进缓冲不外发,等配对 ToolEnd 到达后**Start → End 顺序连续**转发两条事件。保证 chat 渲染层看到的 tool 调用是完整块,不出现半截 open call。
- **#13 Task 跨 job 去重**:aggregator 维护 `tasks map[string]AgentTaskItem`,每个 TaskCreate/Update 进来按 ID 写入(latest wins),forward 一份合并 snapshot。避免 chat checklist 看到 N 份重复条目。
- **进程事件实时流**:Phase 2 期间 process 事件立即外发(Source="group-N" 让 chat 渲染层区分),review 期间用户能实时看到 "[group-1] tool: Read /home/repo/foo.go" 这种进度。
- **异序到达容错**:job-1 先报 Result、其他还没报 Ready 的情况:`doneCount > readyCount` 短暂成立,但**不**触发 outer Result(Phase 还在 buffering);等所有 Ready 后才触发 Phase 2,然后等所有 Done 才触发 outer Result。**Ready 优先于 Done 的合成外发**。
- **没报 Ready 的组**:某个组在 session 起来之前就挂了(启动失败、resume 被拒),它永远不会报 Ready —— 聚合器会一直停在 Phase 1,**所有组的正文都卡在 initBuffer 里**。所以 fan-out 结束(最后一个 markJobDone)时,聚合器补一次 Phase 1 → 2 转换并 replay 缓冲:活下来的组的 findings 照样到 channel。
- **Replay 一致性**:Phase 1→2 转换时,旧 initBuffer 经同一个 `handleStreaming` 路径走完配对/合并逻辑,与 live 事件应用**同一套规则**,行为完全一致。

**为什么 outer sink 能安全接收**:outbound.StreamRunOnceToEmitter 底层是 chan-based,channel send 跨 goroutine 线程安全。aggregator 持锁区只做状态变更,`outer(ev)` 调用在锁外完成,避免持锁回调。

**投递面(channel 上用户看到什么)**:

review 在 channel 上只有这几样东西,顺序固定:

1. **plan 行**(任何 group 产出之前):`🔍 review · codex · open-code-review · 4 subagents (this round)` + 每组一行(`N. 组名 · 文件摘要 — N files`)。plan 由 agent 层产出(`agent.ReviewPlanGroup` + `agent.WithReviewPlanObserver`,fan-out 开始前触发一次),由 command 层渲染。第一行的规则集由 plan 里有没有 builtin 组决定:有就是 nightme 自己的 rubric(`nightme code reviewer`),没有就是 ocr 的规则集(`open-code-review`)。组数说的是 **subagent** 数 —— 每组就是一个独立的 agent session —— 而且是**这一轮**跑的组数(`(this round)`):续跑只跑剩下的组,新一轮可能带着上一轮成功的组,这个数与 verdict 里的组数不是一回事。续跑的 plan 行在每组后面标这次要做什么:`(resumed)`(重新打开该组自己的 session)或 `(re-run)`(开新 session 重发该组的 prompt);普通 review 不带标记。组名带 markdown 元字符(`*` 或 `_`)时按 code span 渲染:glob 里的 `**` 会和另一个组名的 `**` 配成一段粗体,把中间的正文吞掉,所以组名不能裸着躺在 markdown 里;带反引号的组名按原样渲染(code span 会在反引号上断掉)。
2. **每组的 findings**(thread):每组一条回复,正文前带 `[N] ` 编号(N = 该组在 plan 里的位置)。findings 走 **think kind**,所以落在 thread 而不是 card。一条回复放不下一组 findings 时按攒批边界切成连续几条,每条都带同一个编号。组开始产出时会先发一条开始提示(`▶ **[N] 组名** — N files`,同样是 think kind),thread 因此读起来是"一组一段"。开始提示里的组名跟 plan 行一样按 code span 渲染(见第 1 条):提示本身带着粗体,组名的 `**` 会把这段粗体提前关掉。
3. **verdict 行**(card):一行计数,失败的时候再来一块失败块。review 还没到齐时(pending)计数行说的是"到齐了没有":`⚠️ review · 1 of 2 subagents done · 1 finding so far · 1 low` —— 组数是"已完成/总数",findings 数带 `so far`,**这一轮不出 digest**(表是这次 review 的完整报告,半张表会被当成结论)。到齐了(交付)时计数行是完成口径:`✅ review · 2 subagents · 8 findings · 2 medium · 6 low`。两种口径都说的是 subagent 数、findings 数、按 severity 的分布、unparsed 组数 —— 只放计数,不放失败。失败组不在计数行里,而是单独成块,紧跟在计数行下面、digest 上面:

   ```text
   ⚠️ review · 2 subagents · 8 findings · 2 medium · 6 low

   ❌ **1 of 2 subagents failed**
   - `system / **/*.go · Go`

   💡 hint: run `/review --continue` to continue the failed groups
   ```

   块头报几组没跑完(`N of M`:N = 失败的组数,M = 这次 review 的 subagent 数,跟计数行报的是同一个数),每个失败的组一行 `- `,按失败的先后排;组名后面带状态:跑到了 agent 的组没有后缀,没跑到 agent 的组带 `(never started)`,恢复机会已用完的组带 `(already retried)`,既没跑到 agent 也没有存下来的 prompt 的组带 `(not recoverable)`,超时的组带 `(timed out)`(它取代本来的状态后缀——超时组仍然可续跑,见 §2.9)。`💡 hint:` 单独成段 —— 紧跟在列表项后面而中间没有空行的那一行是那个列表项的延续,提示会落进最后一个组的那条 bullet 里。提示 **只在还有失败组可恢复时才出现** —— 承诺必须是续跑做得到的;失败组要么用完了恢复机会、要么救不回来的 run,只有块头和组行,没有这行。失败块里的组名与 plan 行一样按 code span 渲染(见第 1 条)。thread 末尾另有一条收尾提示(`✅ **review done** · ...` 加同一块,think kind),thread 以结果收尾 —— card 与 thread 共用同一份 body,两个面的数字与失败块不会打架。
4. **digest**(紧跟 verdict 行,同一条 card 消息):按 severity 分组的 markdown 表,每个 bucket 一张表,每条 finding 一行。表头是 bucket 名与它的条数(`**high** · 2`),列是 `category` 与 `path`(`path:line`)—— severity 是表头,不是列。`category` 列只在**本次 review 有 finding 报了 category** 时出现,没报的那一格写 `—`;行内的换行/制表符变成空格、`|` 变成 `/`,所以一行 finding 不会撑破列。
   digest 是 findings 的索引,不是它们的正文:每条 finding 只留位置与分类,一条不落。finding 的正文不进 card —— 它在 thread 里(`/think` 开时),或由主 agent 的回答带出(`/think` 关着,默认),合并文本里也有一份给 agent 读。card 因此只跟 finding 的条数成正比,不会被一段长正文撑破。

card 上只有 plan 行、verdict 行和 digest —— findings 原文不进 card,digest 只是它们的索引(位置 + 分类)。digest 走的是 verdict 那条消息(reply kind),所以它不受 `/think` 控制:`/think` 关着时 thread 上没有 findings,card 上的 digest 照样在。

sink 的 drain 在 verdict 之前排空:各组的 findings 还排在 drain goroutine 的队列里,verdict 必须落在它们之后(否则 verdict 会盖过它总结的 findings)。收尾提示在 drain 之前入队(sink 是 FIFO),所以它落在各组 findings 之后。

**组的身份**:组的身份是 `source` + pattern —— 两条规则落在同一个 glob 上就是两个组,所以 verdict 点名失败组时按这两个字段配对,不能只看 pattern。组名说的是这组在 review 什么。nightme 自己的两组是固定名(builtin 组 = `nightme code reviewer`,simplify 组 = `Simplify review lens`,取自它 prompt 的标题);ocr 的组用规则的 `source` 与 `pattern`(`system / **/*.rs`)—— 不用规则正文的首行:那描述的是规则的**第一个** category,而组检查的是这条规则的每个 category。组名后面统一跟一段文件摘要:这组覆盖的文件按扩展名统计,多的在前,最多列三个,其余用 `等`;没有扩展名的文件用自己的文件名参与统计。规则集的名字和组名是两件事:组名说"这组在看什么",规则集说"按哪套规则看的"。

**合并文本不进 channel**:合并文本只进主 agent 的 session —— 它要读全文、要看到失败组的 inline marker、要对照当前工作区核实并修好该修的项;作为 channel 的一份拷贝,它和 thread 里说的是同一件事。承载它的那一轮带一段 frame:主 agent 结合当前 worktree(含未提交改动)逐条判断是否有必要修,在这一轮修复有必要的项并跑相关检查,改动留在工作区不提交,最后汇报修了哪些、忽略了哪些及原因、检查结果。frame 不评价 findings 的可靠性:review 自己不知道哪条对哪条错,任何暗示都会带偏判断。`/think` 只决定是否概述问题内容:`/think` 开着(thread 里有 findings)不要复述 findings;`/think` 关着(默认,thread 是空的)简述每条问题及其影响 —— card 只列位置,不列正文。

**findings 的攒批与交付**:

- 一组的一个 text chunk **不**单独成一条 outbound 消息;按组攒批。
- findings(text)的批**只按字节切**(2 KiB):批攒到组结束才交付,按时间切会把一组 findings 拆成好几条回复。
- thinking 的批按**字节(2 KiB)或时间(2 秒)**切,先到先触发 —— reasoning 是过程,边跑边流。2 秒这一条在**下一个事件到达时**判定 —— 没有 timer goroutine:组停了产字,批就等到它结束时才发。
- 一个 chunk **不会被劈开**:超过阈值的单条事件按原样算一批。
- 批里的多个 chunk 用**换行**连接(和 `sessionText` 拼整段回复的方式一致):一条回复的每个 chunk 都是自成一块的(一句话 / 一条消息),直接拼接会把两句话粘在一起。
- 字节触发的切分在批的**最后一个空行**处切开(markdown 块不被劈开);没有空行就从末尾切。
- 组的终态事件(Result / Error)把该组攒下的 findings **一次性交付**:一条回复,正文前带 `[N] ` 编号;正文太长时按攒批边界切成连续几条。fan-out 结束时(finalize)同样交付所有组剩下的批 —— 没有终态的组也不丢字。
- bridge 可能把回复的**尾巴**留在终态事件上(pi / omp 把最后一段放在 result 事件;claudecode / codex 全走 text 事件、result 为空)。尾巴属于该组,先并进该组的批再交付 —— 否则 channel 永远看不到它。**已经流过的尾巴不重复发**:dsh 把最后一条消息同时放在 text 事件和 result 事件上,组已经说过的话不再说一遍(判定:尾巴是该组已发文本的后缀)。
- 交付出去的一条 = 一个 AgentEvent,**kind 是 think**(findings 走 thread,不是 card),正文前加 `[N] ` 编号(行内,不另起一行)。编号走**文本内部**:outbound 层没有 group 字段,编号必须跟着它命名的正文走。

**findings 的可见性 = think 的可见性**:findings 与提示都走 think kind,所以 chat 的 `/think` 设置决定它们是否送达(`/think` 默认关:findings 与提示都被 gate 丢掉,card 上仍有 plan 行、组清单、verdict 行和 digest(digest 只有位置与分类,没有 findings 正文);findings 正文改由主 agent 的回答带出 —— 承载 findings 的那一轮的 frame 随 `/think` 变;主 agent 那边不受影响 —— 合并文本照常交出去)。

### 2.5.6 边界

- **超大单组**:某 group diff 仍超大(如 `**/*.go` 100 文件 5000 行)→ per-group 字节预算兜底(§2.4 第 7 项),超预算的段按行截断并标记丢弃字节数;极端时按目录二次拆(留后续)。
- **单组超模型 context 窗口**:`_nightme_simplify` group 带全部代码文件,大 changeset 下单个 group 的 prompt 仍可能超出模型的 context 窗口。传输层不受限(管道无长度上限),但模型侧会失败,该 group 标记 failed,其余 group 的 findings 照常汇入。
- **顺序 vs 并发**:默认并发(快);若并发有风险(如 agent 不支持并发 session),可降级顺序(loop 无 sem)——但已验证 delegate bridge 的 session 并发安全(dsh sessionId 多路复用 / 其他独立子进程),默认并发。
- **跨 job 事件流交错**:Phase 2 期间不同 job 的 process 事件在 outer 上**可能交错**(Source="group-N" 区分);**同一 job 内部** ToolStart→ToolEnd 严格配对连续(per-job 缓冲保证)。
- **各组 findings 的到达顺序 = 完成顺序**:一组结束就把自己的 findings 交出去,所以先跑完的组先到(thread 里是 `[2] …` 在 `[1] …` 前面)。编号 `[N]` 是组在 plan 里的位置,读的人靠它认出组;fan-out 结束时(finalize)兜底交付没结束的那几组,那部分是 plan 顺序。
- **Replay vs live 交错**:Phase 1→2 转换时,replay 处理 per-job 旧事件可能与同 job 新到的 live 事件在 outer 上交错。当前实现的已知 minor race:同 job 内 replay 事件 + live 事件少数情况下顺序非严格 chronological。后果仅为 chat 时间线略不规整,无功能影响。修复方案(若需要)是在转换时加 replay-in-progress barrier。
- **未配对 ToolStart**:job 在 ToolStart 后异常结束(无对应 ToolEnd),该 Start 进 buffer 后永远不被 forward——这是合理行为,chat 不会看到半截 call;该 job 的 done 仍会按 Result/Error 触发。
- **orphan ToolEnd**:配对 ToolStart 已先被 replay 转发过的罕见情况——orphan End 也 forward,chat 看到一条无 Start 的 End,可忽略。
- **单组正文超过 2 KiB 且没有空行**:字节触发的切分只能从末尾切,这一条比 2 KiB 大(markdown 块不被劈开的代价);编号照旧在正文之前。
- **一条 chunk 超过 2 KiB**:不劈开,按原样算一批(比阈值大的一条消息是单个事件的下限,不是可以切的东西)。
- **组没产出任何正文**:该组没有可交付的 findings,verdict 行把它算成 unparsed 组(不是 failed);thread 里也不会有它的开始提示。正文有、但解析器读不出来时,该组先拿自己的 session 做一次 schema 重发(§2.5.4),仍读不出来才算 unparsed。
- **一组 findings 装不下一条回复**:按攒批边界切成连续几条,每条都带同一个编号,读者知道它们属于同一组。
- **`/think` 关着(默认)**:findings 与提示都被 think gate 丢掉,card 上仍有 plan 行、组清单、verdict 行和 digest(digest 只有位置与分类);主 agent 那边照常拿到合并文本 —— findings 正文仍在主 agent 的输入里,并由它的回答带出。
- **digest 的表吃 Feishu card 的表格预算**:Feishu 一张 card 最多五张 markdown 表,digest 一个 severity bucket 一张表 —— 五个 bucket 的 review 用光这张 card 的预算,主 agent 回答里的表随后按纯文本行渲染(内容不丢,表的形状没了)。
- **digest 超过一个 Feishu div**:card 的 entry 按 1000 字符切成多个 div,切点落在表与表之间(表之间有空行)或某张表的行之间 —— 后一种情况下后续 div 没有表头,那些行按带竖线的纯文本渲染,内容仍然可读。

### 2.5.7 实现索引

| 概念 | 实现位置 |
| --- | --- |
| 统一 dispatcher(所有 bridge 的 Starter.Review 都走它) | `internal/agent/review.go::ReviewDispatch` |
| ocr Runner 入口 | `internal/agent/review_with_ocr.go::ReviewWithOcr` |
| builtin Runner 入口(ocr 不在 / precompute 失败的 fallback) | `internal/agent/review.go::ReviewWithPrompt` |
| ocr 路径 precompute(ocr delegate preview + rule;ocr 失败退回 Go 枚举) | `internal/agent/review_with_ocr.go::precomputeReviewWithOcr` |
| Go 路径 precompute(gitbase 解析 base + merge-base + 3 git 来源 file enumeration + builtin group 合成) | `internal/agent/review_with_ocr.go::precomputeReviewWithBuiltin` |
| base 分支解析 + `refs/remotes/origin/HEAD` 补写(两条 precompute 路径 + `/me` 共用) | `internal/gitbase/gitbase.go::Resolve` |
| base 未知的失败出口(`ErrBaseUnknown` + chat 里的可执行提示) | `internal/agent/agent.go::ErrBaseUnknown` / `internal/command/review/cmd.go::baseUnknownMessage` |
| `OcrAvailable` 导出函数(`ReviewDispatch` 用) | `internal/agent/review_with_ocr.go::OcrAvailable` |
| 多 job 并发编排(sem cap 4,N 个 goroutine,各自独立 ctx) | `internal/agent/review_with_ocr.go::delegateReviewMultiJob` |
| **session 路径的一次性调用**(Start → SendBlocks → drain → Close;两种终态事件都接;permission 自动放行) | `internal/agent/run_session.go::RunSession` / `::DrainSession` |
| per-group 提示词(context / file list / diff / rule / how-to / schema),按 `g.Pattern` 分 header(ocr / builtin / simplify) | `internal/agent/review_with_ocr.go::assembleGroupPrompt` |
| 按文件过滤 diff(`git diff -- <files...>`,未截断) | `internal/agent/review_with_ocr.go::groupFilteredDiff` |
| per-group diff 字节预算(1 MiB,三段共享 + 按行截断 + 截断日志) | `internal/agent/review_with_ocr.go::groupDiffBudgetBytes` / `::allocateDiffQuotas` / `::fitDiffBody` |
| `BuiltinPrompt` / `simplifyPrompt` 静态 prompt 模板 | `internal/agent/review.go` |
| **三相状态机 + per-job 配对缓冲**(Phase 1 buffering → Phase 2 streaming → Phase 3 closed;pendingToolStarts map per-job;Task 跨 job ID 去重;异序到达容错) | `internal/agent/aggregate_sink.go::eventAggregator` |
| **每组 findings 攒批 + 整组交付**(text 只按 2 KiB 切、thinking 按 2 KiB / 2 秒切、空行处切、`[N]` 行内编号、终态与 finalize 兜底交付) | `internal/agent/aggregate_sink.go::coalesce` / `::flushJob` / `::groupEvent` |
| **每组的开始提示**(组名 + 文件数,think kind) | `internal/agent/aggregate_sink.go::announceGroup` |
| **组的命名与文件摘要**(builtin / simplify / ocr 规则的 source + pattern,扩展名摘要) | `internal/agent/review_label.go::reviewGroupLabel` / `::reviewFileSummary` |
| **每组 findings 解析**(block / 一行 / 宽松块形态 / JSON + severity 归一 + unparsed) | `internal/agent/review_findings.go::ParseReviewFindings` / `internal/agent/review_findings_json.go` |
| **schema 重发**(读不出来的组再问一次,只喂计数) | `internal/agent/review_repair.go::reemitReviewFindings` |
| **fan-out 的 plan 回调**(组清单,fan-out 前触发一次) | `internal/agent/agent.go::ReviewPlanGroup` / `::WithReviewPlanObserver` / `internal/agent/review_with_ocr.go::reviewPlan` |
| **group 列表构造**(ocr/builtin groups + 有代码文件才有 simplify group) | `internal/agent/review_with_ocr.go::reviewGroups` / `::simplifyGroup` |
| **组名的 code span 渲染**(组名带 markdown 元字符时按 code span 渲染;plan 行、失败块、thread 的开始提示共用同一条规则) | `internal/agent/review_label.go::CodeSpan` |
| **代码文件判定**(扩展名表 + 文件名表,白名单) | `internal/agent/codefile.go::isCodePath` / `::codeFiles` |
| **多 job 结果合并**(纯自然语言拼接 + 部分失败 inline marker,无解析/排序/去重/coverage 聚合) | `internal/agent/review_with_ocr.go::mergeRunResults` |
| **合并文本的格式**(段头、段体、`Reviewed N groups.` 首行;fan-out 与命令层共用一份) | `internal/agent/review_document.go::MergeReviewDocument` |
| **review / 续跑共用的 fan-out 内核**(goroutine 编排 + sem cap + eventAggregator + merge) | `internal/agent/review_with_ocr.go::runReviewGroups` |
| **续跑入口**(并发 resume 或 re-run N 个 group、合并成同样的 group 格式) | `internal/agent/review_continue.go::ContinueReviewJobs` |
| **每个 group 的 outcome 观察者**(pattern / source / files / session id / prompt / error / 解析后的 report / 该组自己的输出) | `internal/agent/agent.go::ReviewJob` / `::WithReviewJobObserver` |
| **失败 turn 保留 session id**(进程没了但 agent 侧会话还在,session id 是重新打开它的钥匙) | `internal/agent/run_session.go::drainSessionEvents` / `::ResumeSession` |
| **plan 行 / verdict 行渲染**(card 上的两行;pending 与交付两种口径) | `internal/command/review/render.go::renderPlanLine` / `::newVerdict` |
| **digest 渲染**(按 severity 分组的 markdown 表,接在 verdict 行后面,走同一条消息;每条 finding 一行,只列位置与分类) | `internal/command/review/render.go::reviewDigest` / `::digestTables` / `::digestFindings` / `::sanitizeCell` |
| **完成的组与失败的组的划分**(verdict 行与 digest 共用,两者的计数与行因此不会打架) | `internal/command/review/record.go::reviewRecord.failedGroups` / `::finishedGroups` |
| **thread 的收尾提示**(verdict 的 Markdown 版,走 sink 因此受 `/think` 控制) | `internal/command/review/render.go::reviewVerdictHint` / `::sendVerdictHint` |
| **承载 findings 的那一轮**(合并全文 + frame:核实、修好该修的项、跑检查;`/think` 只决定是否概述问题内容) | `internal/command/review/render.go::reviewPromptFrame` |
| **`/review` 的 review 状态**(按 chat id,只活在 daemon 进程内存里:上下文键、每个 group 的最新状态、累积的 group 清单、每个 group 每轮说了什么、还没交付的 findings) | `internal/command/review/record.go` |
| **交付**(门槛判定 → verdict 行 + findings 表 → 排进 chat 的消息队列;pending 阶段不交付;上下文变了也不交付) | `internal/command/review/deliver.go` |
| **每个 group 的静默阈值**(watchdog / 探针 / 子 ctx / 心跳 sink / 超时错误 / flag 与 config 解析 / 超时报告 / "还活着"报告) | `internal/agent/review_timeout.go` / `internal/command/review/timeout.go` |
| 单元测试(聚合器 / 攒批 / 解析 / 合并 / 并发 / 配对 / session drain / 静默阈值) | `internal/agent/aggregate_sink_test.go`、`internal/agent/review_coalesce_test.go`、`internal/agent/review_label_test.go`、`internal/agent/review_findings_test.go`、`internal/agent/merge_results_test.go`、`internal/agent/fanout_test.go`、`internal/agent/run_session_test.go`、`internal/agent/review_timeout_test.go`、`internal/agent/review_timeout_fanout_test.go`、`internal/command/review/timeout_test.go` |

**不变量与实现的对应**:

- **#1 全异步**:`Handle` 立即返回,goroutine 跑 review,revCtx 派生自 chat session ctx。
- **#2 / #9 session 隔离**:每个 per-job 是独立 `agent.RunSession`(独立进程 / 独立 session + 独立 context),多 job 间不共享、不累积。
- **#3 ctx 派生 + /close 取消**:所有 job 共用 `revCtx`(chat session ctx 派生,run 本身无 wall-clock 上限);每个 job 另有一个自己的子 ctx,静默阈值到点只关掉它自己(§2.9)。
- **#4 单路分发**:交付时 `FormatReviewMessage` 一次产出的合并文本 → 排进 chat 的消息队列,成为 agent 会话的一个回合;**不发 channel**。channel 上是 plan 行 + thread 里每组一条 findings + verdict 行与其下的 digest(digest 只列位置与分类)。
- **#10 自动并发 + sem + merge 一次返回**:`sem chan struct{}` cap 为 `maxConcurrentReviewJobs = 4`;`wg.Wait()` 同步;`mergeRunResults` 一次产出最终 RunResult。
- **#11 单 outer lifecycle**:eventAggregator 的三相状态机在 readyCount/doneCount all-wait 时各合成一次 outer Ready / outer Result,per-job lifecycle 不外泄。
- **#12 per-job ToolStart/End 配对**:eventAggregator 的 `perJob.pendingToolStarts` 按 ID 缓冲 ToolStart,等配对 ToolEnd 时按 Start→End 顺序连续转发。
- **#13 Task 跨 job 去重**:eventAggregator 的 `tasks map[string]AgentTaskItem`,latest-wins 写入,forward 合并 snapshot。
- **#14 分组投递**(新):一组一个 chunk 不单独成消息;findings 按 2 KiB 攒批、组结束时整组交付(think kind,`[N]` 行内编号),太长时按攒批边界切成连续几条;thinking 按 2 KiB / 2 秒 flush(2 秒在下一个事件到达时判定);组的终态与 fan-out 结束各兜底交付一次,不留字;没报 Ready 的组由 fan-out 结束时的 replay 兜底,不留字。
- **#15 verdict 确定性**(新):verdict 行的 findings 计数来自 record 缓存里去重后的 findings,合并文本不解析;失败组算 failed 不算 unparsed;verdict 行与 digest 表取同一份数据,两者不会打架。
- **#16 每个 group 的静默阈值**(新):fan-out 内核给每个 group 一个自己的子 ctx + watchdog;事件流上的任何事件都算心跳,重置计时器;到点先探一次这个 group 的桥,探针有回就不关它(窗口重新计满),探针没回才用 `ErrGroupTimeout` 关掉这个 group,别的 group 不受影响(§2.9)。

---

## 2.6 Simplify lens(nightme-owned,并行 group)

`ReviewWithOcr` 和 `ReviewWithPrompt` 都会追加一个 nightme-owned 的 **simplify** review group,作为独立的并行维度(独立 session turn)跟主 review(ocr groups 或 builtin rubric)一起跑。simplify 不是 prompt 末尾追加,而是一个完整的 reviewGroup,有自己的 Pattern sentinel (`_nightme_simplify`),所以它走跟 ocr/builtin groups 完全一样的 fan-out 路径。

simplify group **只看代码文件**:这 4 个 axis(reuse / simplification / efficiency / altitude)在散文、配置和数据文件上无事可做,而 group 的 diff 预算会被它们花光。所以它的文件清单是 changeset 的代码文件子集 —— 没有代码文件的 changeset 干脆不起这个 group(省一次 session turn)。builtin / ocr group 的 scope 不变:它们仍然 review 全部 tracked 变更文件。

### 来源

简化规则的 4 axes 借鉴自 Claude Code 的 `/simplify` skill(reuse / simplification / efficiency / altitude),但形态调整为 **review findings** 而非 **refactor apply** —— 它产出发现,不自动改代码。

### 实现

```go
// codefile.go
// 代码文件 = 文件名表命中,或扩展名表命中(大小写不敏感)。
// 文件名表先查:CMakeLists.txt 是代码文件,.txt 不是。
func isCodePath(p string) bool

// codeFiles 返回 paths 里的代码文件,保持原顺序。
func codeFiles(paths []string) []string

// review_with_ocr.go
const (
    PatternBuiltin  = "_nightme_builtin"   // builtin group
    PatternSimplify = "_nightme_simplify"  // 有代码文件才追加
)

func simplifyGroup(files []string) reviewGroup {
    return reviewGroup{Pattern: PatternSimplify, Files: codeFiles(files), Rule: simplifyPrompt}
}

// 两条 Runner 路径共用这一个 group 列表构造器
func reviewGroups(pre reviewContext) []reviewGroup {
    groups := slices.Clone(pre.ocrGroups)
    simplify := simplifyGroup(pre.reviewable)
    if len(simplify.Files) > 0 {
        groups = append(groups, simplify)
    }
    return groups
}
```

两个 Runner 函数**主体相同**:都 `pre := precomputeReview*(ctx, workspace); groups := reviewGroups(pre); return delegateReviewMultiJob(...)`。区别只在调哪个 `precomputeReview*`。group 列表为空(没有 reviewable 文件)时,run 报 `ErrNoDiff`,不起 session —— 不跑空 fan-out。

simplify group 的 prompt 通过 `assembleGroupPrompt` 渲染:`switch g.Pattern` 命中 `PatternSimplify` 分支,header 是 `# Simplify review lens (nightme-owned, complementary)`,rule 文本是 `simplifyPrompt` const。

### 代码文件怎么判

白名单:扩展名表(`go` / `py` / `ts` / `rs` / `c` / `sh` / `sql` / `tf` / `html` / …)+ 文件名表(`Makefile` / `Dockerfile` / `CMakeLists.txt` / `BUILD.bazel` / `justfile` / …)。

- 文件名表先查 —— 已知文件名压过扩展名:`CMakeLists.txt` 是代码文件,`.txt` 不是。
- 扩展名匹配大小写不敏感:`main.GO` 是代码文件。
- 以 `.` 开头且没有第二个点的名字只按文件名判:`.gitignore` 不是代码文件。
- 表外的扩展名一律不是代码文件:`.md` / `.txt` / `.json` / `.yaml` / `.lock` / `.ipynb` / 图片音视频 / 二进制都出局。

用白名单而不是黑名单:黑名单漏掉的格式会溜进 review,二进制还得另做识别。

### Scope

| Runner | simplify group 出现? |
|---|---|
| `ReviewWithOcr`(ocr 已装) | ✅ changeset 有代码文件时追加 |
| `ReviewWithPrompt`(ocr 未装 / fallback) | ✅ changeset 有代码文件时追加 |

### ocr 检测的位置(SRP)

`OcrAvailable()` 是 agent 包导出的纯存在性检查(`exec.LookPath("ocr")`)。`agent.ReviewDispatch` 是唯一的 dispatch 点 —— 所有桥的 `Starter.Review` 都是同一行 `return agent.ReviewDispatch(ctx, s, cfg, opts...)`,内部按 `OcrAvailable()` 选 `ReviewWithOcr` 或 `ReviewWithPrompt`:

```go
// 全部 8 个桥的 Starter.Review(单一形态)
func (s *Starter) Review(ctx context.Context, cfg agent.StartConfig, opts ...agent.RunOnceOption) (agent.RunResult, error) {
    return agent.ReviewDispatch(ctx, s, cfg, opts...)
}

// agent.ReviewDispatch
func ReviewDispatch(ctx context.Context, s Starter, cfg StartConfig, opts ...RunOnceOption) (RunResult, error) {
    if OcrAvailable() {
        return ReviewWithOcr(ctx, s, cfg, opts...)
    }
    return ReviewWithPrompt(ctx, s, cfg, opts...)
}
```

`ReviewWithOcr` 内部不再做 `OcrAvailable` 检查或 fallback —— 单一职责:假设 ocr 可用,跑 ocr 委托模式。如果调用方在 ocr 不可用时调它,那是调用方 bug,不该偷偷 fallback。

### 为什么不用 `WithSimplifyPrompt` option

早期 v3-v7 讨论过用 functional option `WithSimplifyPrompt()` 控制 simplify 启用。否决原因:
- simplify 是 simplify-as-group(独立 session turn),不是 prompt 末尾追加的 section —— 没法用 option 控制 prompt 字段
- 默认启用 simplify 比 opt-in/opt-out 简单,且 simplify 的 findings 是低风险补充(默认 severity = `low` / `style`);要不要跑由 changeset 本身决定(有代码文件才有意义),不需要用户开关
- 未来若要 disable,只需把 simplifyGroup 从 group 列表里删,改 1 个 helper 函数



---

## 2.7 续跑未完成的 group(`/review --continue`)

review 是 fan-out:每个 rule group 一个独立 agent session(§2.5)。某个 group 的
session 挂了,这次 review 就**还没完**:那个 group 还能被 `/review --continue` 捡
回来。`/review --continue` 把这次 review 捡起来:**只**续跑那些失败的 group;已经
完成的 group 不再问一遍(否则 findings 会重复出现在输出里)。

**交付的时机是"所有 group 都成功之后"**:只要有一个 group 没成功,这一轮
**不交付** —— 不交给 agent、不出 findings 表,card 上只给 plan 行 + 未完成口径的
verdict 行 + 失败块 + 续跑提示。全部 group 都成功,这一整次 review 才**交付一次**:
一次交付、一张表,表里装下所有 group 的 findings。续跑跑出来的结果与已有的结果
**合并成一份**再交付 —— 合并文本从 record 里重建(§2.5.4),findings 表从 record
的缓存里重建。

一份 review 的结论要么完整要么不交付:残缺的 review 读起来像完整的一份,agent 会
按"完整 review"作答。一组失败就是没到齐 —— 哪怕那组的恢复机会已经用完、谁都捡不
回来了。

失败分两种,续跑也分两种:

- **跑到了 agent 的 group**(有 session id)—— **续跑**:重新打开它自己的 session,
  发一个字面量 `continue`,让 agent 接着上次的上下文把活干完。
- **没跑到 agent 的 group**(turn 在 Ready 之前就死了,没有 session id)—— **重跑**:
  开一个新 session,把它当初那份 group prompt 原样发过去。没有可续的会话,就重跑
  一遍 —— 没有这一条,verdict 行承诺的 `--review --continue` 就是一句兑现不了的
  空话。

重跑的 prompt 是**原样重放**,不是按当前工作区重新拼的:一次续跑覆盖的是一次快照,
续跑的组 talk about 的正是 review 当初看到的那棵树。

`--continue` 还可以带 `--agent`:那是**接管**——换另一个 agent 跑那几组。session 属于
跑它的那个 agent,迁不动,所以接管不是续 session,而是拿存下来的 prompt 在新 agent 上
**重放**那几组(见下面的边界表)。

### 新一轮与续跑对 group 的不同处理

一轮新的 `/review` 与一次 `--continue` 对 group 的处理不一样:

| | 一轮新的 `/review` | 一次 `/review --continue` |
|---|---|---|
| 记录里失败的 group | **放弃**:从组集合里移除,不再出现在失败块,也不再被 `--continue` 捡起 | **捡起**:续跑或重跑它们 |
| 记录里成功的 group | 保留,连同它们的 findings | 保留,不再问一遍 |
| 本轮的 group | 进入组集合 | 进入组集合 |

一组有且只有一次恢复机会。新的 `/review` 不是那次机会 —— 它从头再审一遍,失败的
group 不再跨轮累积:组数不再只增不减,失败块也不再点名用户没见过的组。

### record 的生命周期与上下文键

record 按 chat id 记在 factory 的内存里,存着这次 review 的组集合、每个 group 的
状态、还没交付的 findings、每轮各组说了什么。它带着一个**上下文键**:

| 键 | 取值 |
|---|---|
| cwd | 这一轮 review 起跑时的工作区 |
| session id | chat 选中的 agent session 的 agent-side session id |

上下文键在三个点被比对,任一点对不上,这份 record 就属于别的对话:

| 检测点 | 对不上时 |
|---|---|
| 查 record(`--continue`) | 当作没有 record:报 `❌ no review to continue — run /review first`,旧的丢弃 |
| 写 record(新一轮合并) | 旧的 record 丢弃,本轮的结果作为新 review 的开始 |
| 交付前 | 不交给 agent,报"上下文变了,findings 没有交付" |

`/new` 换掉了 agent 的对话上下文,`/cwd` 换掉了工作区 —— 两者都让上下文键对不上。
上下文键的 session id 是 agent 侧会话的身份,`AgentSession.New` 在 bridge 重置之前
先清掉它:bridge 的 `New()` 返回后新的 Ready 才带新 id 到达,不清就有约 100ms 的
陈旧窗口。bridge 重置失败时那个 id 放回去 —— 旧对话还活着,后来的 resume 还要找得到它。

交付成功后 record 的内容清空(组集合、plan、findings、contributions),只留一个"已
交付"标记:下一次 `/review` 的组数只算它自己的组。记录还属于这一轮时才清空 ——
交付在飞的时候并进来的新一轮自己拥有这份记录。

### 组数的口径

一次交付里的组数只有一个来源:

- verdict 的 `N subagents` = 这次 review 的组集合大小。
- 交付正文的 `Reviewed N groups.` = 同一组 group —— 交付时每个 group 都成功,每组
  一段。
- plan 行的组数 = **这一轮**跑的组数,带 `(this round)` 限定。续跑只跑剩下的组,
  新一轮可能带着上一轮成功的组,三个数不是一回事。

### 续跑需要的状态

| 状态 | 来源 | 说明 |
|---|---|---|
| runner | 上一次 review 跑的那个 agent;`--continue` 带 `--agent` 时是那个 agent | session 属于某个 agent,换不了,所以 `--continue` 不走四级 runner 解析 |
| workspace | 上一次 review 的 workspace | session 属于那个 workspace;换 cwd 会让 agent 看错文件,那样的 record 也不再是这次 review 的 |
| 每个 group 的 session id | group 自己的 agent session | 失败的 group 也必须能捞回 session id,否则没有可续跑的 session |
| 每个 group 的 prompt | group 自己那份组装好的 prompt | 没跑到 agent 的 group 重跑时要发的东西;没有它就无从重跑;接管时也是它 |
| 每个 group 每轮说了什么、攒下的 findings | 每个成功 group 每一轮的产出 | 交付时的合并文本与 findings 表从这些累积出来重建,一轮只交付一部分就等于没交付 |

第三项是唯一需要动底层的地方:`drainSessionEvents` 的失败路径原本返回空
`RunResult`,session id 只留在 error 的 audit 后缀里。失败路径现在返回带上
session id(和 model)的 result —— 进程没了,但 agent 侧的会话还在,session id
就是重新打开它的钥匙(`agent.ResumeSession` 把 `StartConfig.SessionID` 交给
bridge,bridge 用自己的方式 resume:`--resume <id>` / `resume_id` /
`--session-id <id>` / ACP 的 `session/resume` 或 `session/load` / dsh 的 session
握手)。bridge 拒绝 resume 时报 `agent.ErrResumeUnhealthy`,不会静默开一个新
session。

### fan-out 内核复用

fresh-session 的 review 和续跑共用同一套 fan-out 内核
(`internal/agent/review_with_ocr.go::runReviewGroups`):goroutine 编排、sem 上限
4、eventAggregator(单 outer lifecycle)、`mergeRunResults`(同样的
`### Group: pattern <p> — files: …` 段落 + inline `failed:` 标记)。两者的差别只有
"每个 group 跑什么":review 跑新 session + group prompt,续跑按组的状态跑 resume 的
session + `continue`,或跑新 session + 该组存下来的 prompt。

`agent.ContinueReviewJobs` 是续跑的入口:传入若干 `ReviewJob`(pattern / source /
files / session id / prompt)和要发的文本,并发跑,事件走同一个 aggregator,回复按同样
的 group 格式合并。续跑的组在 thread 里的呈现方式与 review 完全一致:每组一条
findings + 开始提示,末尾一条收尾提示;card 上的 verdict 行与 findings 表说的却是
**整次 review**(先前几轮跑完的那些 group 也在里面)。组名沿用
review 时那一个 —— `source` 与 pattern 一起构成组的身份,所以 record 里存着 source。
编号是**重排**的:续跑的 plan 只含续跑的那几组,所以它们从 1 重新编号(编号是组在
**这次 run** 的 plan 里的位置,不是跨 run 的稳定 id)。续跑的 plan 行另外标出这次对
每组做什么:`(resumed)` 或 `(re-run)`。

### 续跑状态放在哪

`/review` 命令的 factory 按 chat id 记着**这个 chat 还没交付完的那次 review**:runner /
上下文键 / 每个 group 的最新状态 / 累积的 group 清单 / 每个 group 每轮说了什么 /
还没交付的 findings。factory 每个 daemon 进程建一次,所以这份状态
只活在进程内,daemon 重启即丢 —— 重启后 `--continue` 报
`❌ no review to continue — run /review first`。落盘不在这条路径上:resume 状态
不需要持久化,一个 chat 也绝不续跑另一个 chat 的 review。

每个 group 的 outcome 由 fan-out 内核通过 `agent.WithReviewJobObserver` 回调交给
命令层:pattern、source、files、session id、prompt、error,外加该组自己的输出与解析
出来的 findings。失败 group 的 session id
一并保留 —— 那正是下一轮 `--continue` 要用的;prompt 也一并保留 —— 那是重跑时要发的
东西。每个失败的 group 都会在 daemon log 里留一条 WARN(`/review: group failed` /
`/review --continue: group failed`),带组名、runner、错误和该组有没有跑到 agent;
失败原因太长,只进 log,不进 verdict 行。

一轮 run 结束时,记录这样合并:

- **group 的状态**按 `(source, pattern)` 合并:新一轮对某个 group 的说法**整条替换**
  旧的那条 —— 新一轮把它审成了成功就是成功,失败了就是失败。每一轮有编号(按开始的
  先后),**先开始的那一轮不覆盖后开始的那一轮的状态** —— 它只把自己找到的东西添
  加进来。放弃失败 group 的那一步也在这道闸门里:先开始的那一轮不许放弃后开始
  的那一轮找到的失败 group。
- **group 清单**(plan)按 `(source, pattern)` 合并:先出现的标签与位置为准。
- **contribution**(每个成功 group 每轮一条)只追加,不替换 —— 同一 group 跑过两遍,
  两条 contribution 都留着。合并文本取每组最新的那份产出,更早的那份只在带着后面几份
  没有的 finding 时才留下。
- **findings** 只追加,按 `(group key, path, content)` 去重:三者全同算同一条,只留
  第一份(第一份的 line / severity / category 就是缓存里那份的值)。不同 group 报同一个
  path + content **不合并** —— 两个 group 的独立判断各算一条。
- **run 级备注**(比如补写了 `refs/remotes/origin/HEAD`)跟着记录走,交付时一起进
  合并文本 —— 备注说的是这次 review 做过什么。
- **交付标志**:这一轮往缓存里加了新的 contribution,记录就回到"还没交付"。

一轮新的 `/review` 在合并之前先把记录里失败的 group 放弃:它们的 state、它们的产出、
它们的 findings 一起离开这次 review。成功的 group 连同它们的 findings 留着 —— 那
是已经付出的劳动。

一个 group 都没跑出来的 review(没有 diff 可 review、bridge 不支持 review)不动记录:
没有新的东西可加,上一次 review 没收尾的 group 依然没收尾。续跑时组重开 session 会
丢掉它的 prompt(续跑发的是字面量 `continue`,不是那份 prompt),所以 prompt 从上一次
记录里带过来 —— 没有它,后面的接管就没有东西可重放。

### 边界

| 场景 | 行为 |
|---|---|
| 本 chat 没有 review 记录 | `❌ no review to continue — run /review first` |
| 本 chat 有 review 在跑 | `❌ a review is already running in this chat` |
| 记录属于别的上下文(换过对话或工作区) | `❌ no review to continue — run /review first`,旧的丢弃 |
| 上一次 review 每个 group 都完成了 | `ℹ️ the last review completed — nothing to continue` |
| 失败的 group 跑到了 agent(有 session id) | 续跑:重开该组自己的 session,发 `continue` |
| 失败的 group 没跑到 agent,但存下了 prompt | 重跑:开新 session,原样重发该组的 prompt |
| 失败的 group 既没有 session id 也没有 prompt | `ℹ️ the unfinished group has no session and no prompt to re-run — nothing to resume` |
| 失败的 group 已经恢复过一次(还是失败) | `ℹ️ the unfinished group was already retried — nothing to resume` |
| 记录的 agent 已经不在注册表里 | `❌ unknown agent "<name>"` |
| bridge 拒绝 resume(`ErrResumeUnhealthy`) | 该 group 在合并文本里 inline 标 failed |
| 续跑又失败 | 该 group 的恢复机会已用完:review 仍未到齐,不交付,死组在失败块里点名 |
| 所有 group 都失败 | 不是硬失败:review 还是 pending,card 给失败块 + 续跑提示,不把 findings 交给 agent |
| pending 期间又跑了一次 `/review` | 记录里失败的 group 被放弃,成功的 group 连同 findings 留着;本轮的 group 加入组集合 |
| review 在跑的时候 `/new` | 交付前的上下文闸拦下:不交给 agent,chat 里说明上下文变了、findings 没有交付 |
| 交付之后又跑 `--continue` | `ℹ️ the last review completed — nothing to continue` |
| 交付之后又跑 `/review` | 记录是空的:新一轮的 findings 不带上一次的,组数只算它自己的组 |
| `--continue` 带的 `--agent` 是另一个 agent | 接管:那几组拿存下来的 prompt 在新 agent 上重放(旧 session 不重开) |
| 接管时某组没有存下 prompt | `ℹ️ the unfinished group has no prompt to re-run on another agent — nothing to resume`(session 属于旧 agent,迁不动,没有 prompt 就重放不了) |
| 失败的 group 的恢复机会已经用完(操作者自己 `-c` 过) | 接管也不捡它:恢复额度是操作者自己的重试,接管不消费它,也不绕过它 |
| `--continue` 带的 `--agent` 就是记录里的 agent | 与不带 `--agent` 完全一样:续 session,失败即用掉那组的恢复额度 |
| 接管又失败 | 那组的恢复额度**没有**用掉:接管是"换 agent 接手",恢复额度留给操作者自己的重试 |

`--continue` 与 `--global` / `--unset` 互斥:那两个 flag 选的是"这次用哪个 runner",
而 `--continue` 续的是"上一次那个 runner"。`--continue` 与 `--agent` **不**互斥:
`--agent` 在这里是接管。接管的记录写回时换成这次的 runner,所以操作者之后手动
`/review --continue` 续的是最后一个 agent 的组。

---

## 2.8 中止正在跑的 review(`/review --abort`)

review 是异步的:命令立刻返回,goroutine 跑 fan-out,可能跑好几分钟。`/stop` 只停
chat session 选中的那个 agent session,够不到 review 自己的 one-shot session;
`/close` 把整个 chat session 拆了,对"这次 review 太慢了"来说代价太大。
`/review --abort` 就是那个"只停这次 review"的开关。

### 中止怎么传到 agent session

命令层拿不到 fan-out 的 agent session:它们是 `agent.RunSession` /
`agent.ResumeSession` 建的,归 fan-out 自己所有。命令层唯一能碰到的把手是
**这次 run 的 ctx**。取消它,底层顺着这条路收摊:

```text
revCtx 被取消
  → drainSessionEvents 看到 ctx.Done() 返回    (internal/agent/run_session.go)
  → ResumeSession 的 `defer a.Close()` 跑掉    (internal/agent/run_session.go)
  → Agent.Close() → driver.Close()              (internal/agent/agent.go)
  → agent CLI 子进程收到 EOF / SIGINT,proc.AgentGrace(3s SIGTERM→SIGKILL) 兜底
```

agent 侧的会话还在:bridge 在 Ready 事件上交付的 session id 就是 `--continue`
交还给 bridge 的 `StartConfig.SessionID`,bridge 用自己的 resume 机制重新打开它
(`--resume <id>` / `resume_id` / `--session-id <id>` / ACP `session/resume` /
`session/load` / dsh 的 session 握手)。

### run 的注册表

命令 factory 按 chat id 记着这个 chat 正在跑的 run(最老的在前),每个 run 一个
handle:取消函数、goroutine 结束信号、runner、种类(`review` / `continue`)、开始
时间,以及一个"还能不能中止"的标记。run 的 ctx 在 goroutine 启动**之前**就建好并
登记 —— 否则命令刚返回就到的 abort 会和登记抢跑。run 的 goroutine 结束时把自己
从注册表里摘掉。

那个标记管的是 abort 够得着的范围:

- **fan-out 结束**时标记被清掉 —— group 的 session 已经关了,findings 已经在手,
  没有东西可停。已经入队的投递另有归属:命令 factory 记着每个 chat 还在队列里的
  投递,abort 把它们从队列里撤掉(§2.10)。
- **abort 落地**时标记也被清掉 —— 第二次 abort 不该把同一个 run 再报一遍。

abort 停的是**最新的、还能停的那个** run;没有可停的 run 时它答"没有 review 在
跑"。

### 怎么认出"被中止"

run 的 ctx 用 `context.WithCancelCause` 建,abort 用一个哨兵原因取消它:

```go
var errReviewAborted = errors.New("review aborted")
```

`context.Cause(revCtx)` 只有在用户中止时才等于这个哨兵。chat 的 ctx 被取消
(daemon 关闭走 `ResetContext`)时,原因是 `context.Canceled` —— 那不是中止,是关闭:
run 照常报失败,不发中止通知。

### 中止之后

- 被中止的 run 仍然写它的 record:每个 group 一条 outcome,带 session id。停掉的
  group 因此还能被 `--continue` 收尾(到过 agent 的那几组续跑,没到的那几组重跑)——
  这正是"中止"而不是"关 chat"的意义。
- 被中止的 run 报 `cancelled`,在自己的那条消息上发一条中止通知;不发 verdict 行,
  也不把合并后的 findings 交给 chat session 的 agent session。
- 已经跑完的 group 的 findings 已经流进 chat 的 thread(`/think` 开着才看得见),
  但**不进**主 agent 的上下文:`--continue` 只续跑没跑完的 group,不会把已经跑完
  的 group 再问一遍,也就不会替它们把 findings 交给 agent。要让 agent 看到它们,
  只能让这次 review 正常跑完(它的交付会把 findings 交给 agent)。
- 已经入队的投递会被 abort 从 chat 的队列里撤掉:被中止的 review 的 findings 不该
  在之后照常投出去。撤掉的投递对应的消息 settle 成中止,findings 留在 record 里。
- abort 命令自己答一条:点名被中止的 runner、它已经跑了多久、这个 chat 还有几个
  run 在跑、run 是否还在收尾。它最多等 5 秒等 run 收完 —— 答完就意味着 agent
  session 已经关了,紧接着发的 `--continue` 不会被"a review is already running in
  this chat"挡掉。
- 一个 chat 有多个 run 在跑时,abort 只停最新起的那一个(下一次 `--continue` 接手
  的就是它),并在回执里说清楚还有几个在跑。

### 边界

| 场景 | 行为 |
|---|---|
| 本 chat 没有 review 在跑,队列里也没有待投的 findings | `ℹ️ no review is running in this chat`;结论 `noop` |
| `--abort` 在没有 workspace / 没有选中 agent 的 chat 里 | 同上 —— 中止两者都不需要 |
| `--abort` 与 `--continue` / `--agent` / `--global` / `--unset` 同用 | 报错,点名两个 flag;不碰任何 run |
| fan-out 停在两组之间 | 剩下的组同样被取消;这个 run 的每个 group 都落进 record |
| 某个 group 中止前没到 agent(没有 session id) | 没有 session 可以重开 —— 下一次 `--continue` 报"没到 agent,没有东西可续" |
| 续跑里排在并发闸后面的 group 被中止 | 它没来得及 spawn,所以没有自己的 session id;record 里沿用它本来要重开的那个 session id,下次 `--continue` 还能续 |
| agent CLI 在 flush 会话状态之前就被杀掉 | bridge 拒绝 resume(`agent.ErrResumeUnhealthy`);该 group 照旧 inline 标 failed |
| review 跑着的时候 chat 关了 | 父 ctx 被取消,原因是 `context.Canceled` 而不是中止哨兵 —— run 报失败,不发中止通知 |
| abort 落在 run 已经结束之后 | run 已经不在注册表里 —— `ℹ️ no review is running in this chat` |
| abort 落在 fan-out 结束之后、投递还在队列里等着 | run 不再可中止,但队列里的投递被撤掉:findings 不进 agent,消息 settle 成中止 |
| abort 落在投递已经被 bridge 拿走之后 | 撤不回来了:回执说"findings 已经在路上",交付照常走完 |
| abort 落在 fan-out 结束之后、投递还没入队 | run 不再可中止,`ℹ️ no review is running in this chat`;交付照常走,findings 照常交给 agent |
| 同一个 run 上再 abort 一次 | 第一次已经把 run 标记成"停过了" —— 第二次不回执同一个 run(有别的可停 run 就停那个) |
| abort 的 5 秒等超时(bridge 卡在 close 上) | 回执说 review 还在收尾;run 在后台继续收 |
| 一个 chat 里有多个 run 在跑 | 只停最新的那个;回执说还有几个在跑 |
| 正在跑的 `--continue` 被 abort | 同 handling;续跑的 group 带 session id 落进 record |

---

## 2.9 每个 group 的静默阈值(`/review --timeout`)

review 是 fan-out:每个 group 一个独立 agent session(§2.5)。一个 subagent 卡死
——进程还活着,但不再产出任何东西(挂住的 API 调用、bridge 没察觉的死管道)——
会把它的 session 一直挂着:run 永远不结束,这个 group 的 findings 永远不来,group
也不会被记成 failed,于是 `--continue` 无从捡起。

阈值解决的就是这件事:**每个 group 有自己的静默窗口**。窗口到点时 group **不直接被
关掉**:watchdog 先探一次这个 group 的桥,桥不应答才把它关掉,run 报告它超时,而它
仍然可续跑(§2.7)。

### 判据:心跳 + 探针

**心跳 = 该 group 的 session 事件流上的任何一个事件**:`EventAgentReady` /
`EventAgentText` / `EventAgentThinking` / `EventAgentToolStart` /
`EventAgentToolEnd` / `EventAgentTaskCreate` / `EventAgentTaskUpdate` /
`EventAgentPermission` / `EventAgentPermissionSettled` / `EventAgentResult` /
`EventAgentDone`。每来一个心跳,这个 group 的静默计时器就重新开始。

心跳不是 ping/pong 协议:没有任何 bridge 有这个协议(`pty` 连协议都没有),
`driver.Keepalive` 只看子进程活没活(活着 ≠ 在干活),而 fan-out 层拿不到
subagent 的进程句柄。事件流是唯一一条跨 bridge 都有的"subagent 还在干活"的信号。

**但心跳量的是"渲染出来的事件",不是"进度"。** 攒批的 bridge 在干活的时候一个字都
不吐:codex 在 `initialize` 时用 `OptOutNotificationMethods` 关掉了
`command/exec/outputDelta`、`item/agentMessage/delta`、`item/plan/delta`、
`item/fileChange/outputDelta`、`item/reasoning/summaryTextDelta`、
`item/reasoning/textDelta`,translator 只在 `item/completed` 才吐 text / thinking;
omp 的 `text_delta` / `thinking_delta` 只进 buffer,到 `text_end` 或工具边界才发事件,
`tool_execution_update`(工具的部分输出)被直接忽略。于是一次长生成、一次长命令,
事件流上一个字都没有——**正在干活的 group 看起来是"静默"的**。只按心跳关人,会把
长生成误杀成超时。

所以窗口到点时的判据是**先探后杀**:

**探针 = 向这个 group 的 bridge 发一次 `(*agent.Agent).Ping`**,问它的控制通道还答不
答。探针有回 = 桥还活着(在忙);探针没回 = 桥不应答(卡死)。探针 30 秒为限,ctx 从
这个 group 自己的子 ctx 派生——用户中止时探针立刻返回。

探针跑在自己的 goroutine 里:管道写不是 context-aware 的(claudecode 的 `Ping` 先
`writeLine` 再等回答,CLI 停了读就会把写堵住),探针不能被它拖住——拖住了这个 group
就没有看门狗了。被丢下的那个 goroutine 在 bridge 关掉传输时结束(聊天回合自己的
停滞检测也是这么做的,见 `internal/agentsession`)。

每个 bridge 的探针都是它自己协议里最轻的一句:

| bridge | 探针 |
|---|---|
| claudecode | `control_request`(走控制通道,不进模型上下文) |
| codex | `getAuthStatus` |
| acp(cursor / copilot / opencode / mcode / kiro 共用) | 自己的探针方法 |
| omp / pi | `get_state` |
| dsh | `Health` |
| pty | 子进程存活检查 |

用 JSON-RPC 错误作答的 bridge(codex / acp)按"有回"处理:桥答了,只是答的是"这个
方法我不认"。

### 阈值到点时的判定

| 情况 | 行为 |
|---|---|
| 探针有回 | **不关这个 group**:静默窗口从探测那一刻起重新计满(再给一个完整窗口),chat 收到一条"该组还活着、只是没出声"的提示(静默时长从**该组最后一个事件**算起,所以它随着 group 一直沉默而变长) |
| 探针 30 秒内没有回答 | 关掉这个 group:ctx 用 `ErrGroupTimeout` 取消 → 走既有的超时收场路径 |
| 探针报错(bridge 报错、管道已断、会话已关) | 同上:判定超时 |
| group 还在 spawn,句柄还没拿到 | **不判定**:探针发不出去,窗口重新计满(bridge 自己的握手有上限,spawn 不会拖过一个窗口) |
| 两轮之间(turn 结束、re-emit 未开始),句柄已失效 | 同上:不判定 |
| 探针在飞时 group 的 ctx 被取消(`--abort` / run 收尾) | 这个 group 以"取消"结束,**不算超时** |

探针期间**不持有 watchdog 的锁**:`beat()` 是在 drain 的事件 sink 里调的,锁住会把
这个 group 的事件流堵住。探针返回后,watchdog 在锁内核对句柄还是不是同一个(句柄
每换一次,generation 递增):回合已经换了句柄,这次探针问的是上一轮,只重新武装窗口,
不判定超时。探针在飞的时候 group 出了事件,同样只重新武装。

### 阈值从哪来

优先级:**flag → config → 内置默认**。内置默认是 `agent.DefaultReviewGroupTimeout`
= 30 分钟(与聊天回合自己的停滞检测同一个量级)。

| 来源 | 写法 | 说明 |
|---|---|---|
| `--timeout <dur>` / `-t <dur>` | `30m` / `90s` / `1h` | 这次调用生效;`0` 表示关掉阈值 |
| `review.timeout` | `~/.nightme/config.yaml` 里的 duration 字符串 | 整机生效;`0` 表示关掉阈值 |
| 内置默认 | 30 分钟 | flag 与 config 都没说时用这个 |

`--timeout` 的值用 `time.ParseDuration` 解析:解析不了是用法错误,负数是用法错误。
config 里的值解析不了(或文件读不了)只告警,review 照跑,用内置默认:

```
⚠️ review.timeout "soon" is not a duration — using 30m0s
⚠️ cannot read review.timeout from /home/me/.nightme/config.yaml: … — using 30m0s
```

阈值是**每次调用 / 整机**两个粒度,不是全局持久化的:`/review --global` 落的仍然
只有 runner(`review.agent`),`review.timeout` 只读不写。

### 阈值怎么落地

阈值是 fan-out 的事:"一个 group = 一个 subagent"只存在于 fan-out 里。共享的
session drain(`drainSessionEvents`)同时服务 `/gtw commit` / `/gtw pr`,不该知道
review 的语义。

`runReviewGroups`(`internal/agent/review_with_ocr.go`)给每个 group:

- 一个自己的子 ctx(`context.WithCancelCause(runCtx)`)——取消它不影响 run,也不
  影响别的 group;
- 一个自己的 watchdog(`internal/agent/review_timeout.go`):`time.AfterFunc` 计时器
  + 最近一次心跳的时间戳。计时器到点时,如果窗口内有心跳就重新武装(下一次到期
  落在 `lastBeat + 阈值`),否则探一次桥:探针有回就重新武装并报"还活着",探针没回
  才用 `ErrGroupTimeout` 取消这个 group 的 ctx。

**探针要问到 bridge,就得拿到这个 group 的 agent 句柄。** 句柄平时埋在
`agent.ResumeSession` 内部(`Start` → `SendBlocks` → drain → `Close`),所以有一条
通道把它递出来:`agent.WithSessionHandle`(`func(*Agent)`)——`ResumeSession` 在
`s.Start` 成功之后把活的 agent 交给调用方,session 结束时再交回一个 nil。句柄的
生效期与回合对齐:回合开始时 set,回合结束时 clear。schema re-emit 那一轮
(`reemitReviewFindings`)重开的是新 session,它拿到的是自己的句柄。

group 的 turn 因此按既有链路收场:ctx 取消 → `drainSessionEvents` 在 `ctx.Done()`
上返回 → `ResumeSession` 的 `defer a.Close()` → `driver.Close()`(SIGTERM,宽限期
后 SIGKILL)。没有新的关闭路径,也不直接给进程发信号。

计时器从 **group 的 goroutine 真正开跑**那一刻起算——也就是它抢到并发槽位之后。
等槽位的时间不算这个 group 的静默;它的 spawn 在计时窗口之内。

事件 sink 变成复合的:先记心跳(aggregator 就算丢掉这个事件,心跳也算数),再把事件
原样转给 aggregator 的 per-job sink(per-job 终态计数不受影响)。schema re-emit
那一轮(`reemitReviewFindings`)拿到的是**只记心跳、不转发**的 sink:它是 group 的
活动(要重置计时器),但它不能再给同一个 job 贡献第二个终态。

阈值到点时,group 的哪一段工作被切掉,决定它算不算超时:

- turn 被切 → 该 group 超时。
- turn 完成了,但 re-emit 那一轮被切 → 同样算超时:活没干完,而且还能续。
- 两段都干完了,计时器随后才响 → 该 group 照旧算成功,它的 findings 不丢。

也就是说,"超时"说的是**这个 group 的活被切断了**,不是"计时器响过"。一个把活干完
的 group 不是超时——把它记成超时会让它的 findings 从合并文本里消失,那是白丢。

### 报告

**探针有回**(group 还活着,只是没出声)时,chat 收到一条:

```
⏱️ nightme code reviewer — silent for 30m0s but its bridge still answers; it keeps running
```

它走 `messages.OutReply`,所以 `/think` 关着也看得见。名字按 `agent.CodeSpan` 处理:
带 `*` / `_` 的组名要包成 code span。静默时长从该组最后一个事件算起——一个连着被探
了几轮的 group 报的是它总共沉默了多久,不是一个窗口的长度。

**探针没回**(真的超时)时,超时是一个 failed group,所以该有的标记都有,另外还多
一处:

| 位置 | 内容 |
|---|---|
| run 自己的消息 | `⏱️ 1 of 3 subagents timed out — no heartbeat for 30m0s (nightme code reviewer) → /review -c` |
| verdict 行 | 失败块里的一行:组名 + `(timed out)`;块尾照旧有 `💡 hint: run /review --continue …` |
| 合并文本(inline) | `### Group: pattern <p> — failed: review group "nightme code reviewer" timed out after 30m0s without a heartbeat` |
| run 的 outcome data | `timed_out_groups: "<n>"`(成功交付的 run 和失败的 run 都带) |

run 自己的消息走 `messages.OutReply`,所以 `/think` 关着也看得见;它在 sink 排空
之后、verdict 行之前发出。多个 group 超时时,名字用 `, ` 连起来。

### 超时之后还能续跑

超时**不**吃掉这个 group 唯一的恢复机会:环境卡住了,不是 group 的内容不对,用户
应该还能再试一次。于是:

- 跑到了 agent 的 group(session id 还在)→ `--continue` 重开那个 session;
- 没跑到 agent 的 group(存着 prompt)→ `--continue` 用那份 prompt 重跑。

续跑里又超时的 group 同样不算 spent,还能再续一次。

### 边界

| 场景 | 行为 |
|---|---|
| 一个 group 卡死,其它 group 正常 | 只关掉卡死的那个;别的 group 的 findings 照常合并、照常交付 |
| 所有 group 都超时 | 所有 subagent 被关掉;run 失败(`all N review jobs failed`),发失败回复,超时通知照发 |
| group 在到达 agent 之前就超时(没有 session id) | `--continue` 用存下的 prompt 重跑它 |
| group 在 `EventAgentReady` 之后超时 | session id 留在 record 里;`--continue` 续那个 session |
| 续跑里又超时 | 该 group 不算 spent,还能再续 |
| `--timeout 0` | 这次调用没有静默阈值,行为跟以前一样 |
| config 里的 `review.timeout` 不是 duration | 告警,用内置默认(30m),review 照跑 |
| config 文件读不了 | 告警,用内置默认,review 照跑 |
| `--timeout` 与 `--abort` / `--unset` 同用 | 用法错误,两个 flag 都点名,不跑 review |
| `--timeout` 与 `--global` 同用 | 允许:runner 照落盘,review 用这个阈值跑 |
| 一个 group 憋着一次长 LLM 调用,超过阈值没动静 | 桥还在应答 → 不关它,窗口重新计满,chat 收到"还活着"的提示 |
| 探针的写被 bridge 堵住(CLI 停了读 stdin) | 探针在自己的 goroutine 里跑,30 秒到点就走:这个 group 判成超时,被关掉 |
| 一个 group 憋着一次长 LLM 调用,桥也不应答了 | 判定超时:关掉这个 group,还能 `--continue` |
| 探针在飞时用户 `/review --abort` | 探针立刻返回;该 group 以"取消"结束,不记超时,不发超时通知(中止分支先返回) |
| 探针在飞时 run 的 ctx 被取消(daemon 关闭) | 同上,按取消收场 |
| group 还在 spawn,句柄还没拿到 | 不判定超时,窗口重新计满 |
| 探针一直有回,group 一直不结束 | group 一直活着;run 不结束;findings 不交付(全部分组成功才交付);用户用 `/review --abort` 收手。**没有硬上限** |
| 阈值在 schema re-emit 那一轮到点 | 该 group 记成超时(re-emit 被切 = 活没干完),还能 `--continue`;turn 与 re-emit 都干完、计时器随后才响的 group 照旧算成功,findings 不丢 |
| 阈值到点的瞬间 bridge 正好发终态事件 | 谁先谁赢:阈值先到,该 group 记成超时 |

---

## 2.10 交付:findings 怎么进 agent 的对话

review 的成果交给 agent 的路径是 **chat 层的消息队列**,不是直连 agent session。

直连那条路(`as.SendBlocks` + 一个 replyTo 覆盖)在 agent 忙的时候会被拒:agent
session 手上已经有一个回合在跑,再塞一个进去就会被拒(`a turn is still in
flight`)。被拒的成果只留在 review 的 record 里 —— 而 record 只活在 daemon 进程
内存里,daemon 重启即失,chat 换工作区或换 agent session 也作废,`/review
--continue` 也捡不回来(它只续跑失败的 group)。于是这一轮 review 算出来的
findings 永远进不了 agent。

队列那条路是 chat 本来就在用的路:普通消息进来时 agent 忙就留在队列里,等上一
个回合结束再出队。findings 走同一条路,agent 忙就排队等着,不忙就立刻成为 agent
的一个回合。

### 队列里的一条消息

findings 排进队列时是一条 `chatsession.Message`:

| 字段 | 取值 |
|---|---|
| `ID` | `/review` 这条命令的 message id(也是这一轮的 reply 锚点) |
| `ChatID` | chat id |
| `Blocks` | 合并后的 findings 全文(`FormatReviewMessage` 的前缀 + frame) |
| `Kind` | `MessageKindQueue` —— 屏障 |
| `ReceivedAt` | 入队时刻 |

`Kind` 是屏障:findings 自己成一轮,不与队列里相邻的普通用户消息合并。普通用户
消息先走一轮,findings 后面单独一轮,两轮的锚点各归各的。

### 两段式结论

review 的 settled 结论分两段报:

| 阶段 | 何时 | `Success` | `Status` | 话术 | `Data` |
|---|---|---|---|---|---|
| 1 | fan-out 结束、findings 入队之后 | `true` | `0` | 空 | `agent`、`groups`、`unfinished`、`findings`、`queued` |
| 1(未完成时) | fan-out 结束 | `false` | `500` | `"%d of %d groups unfinished"` | 同上 + `pending` |
| 2 | 承载 findings 的那一轮结束 | `true` | `200` | 自评话术 | `delivered`、`addressed`(另写 `agent`、`findings`) |

阶段 1 的 `Status` 是 `0`,这样两段的先后顺序不影响结果:合并时带非零 `Status`
的那段胜出。阶段 1 不写 `delivered`,阶段 2 不写 `queued` —— `Data` 是逐键合并、
后者赢,两段都写的键会被后写的那段盖掉。

### 基线什么时候抓

自评的基线(工作区快照)抓在**交付那一刻**,不是 fan-out 结束时:排队等着的时候
agent 可能一直在干上一轮的修复,工作树会变;基线抓早了会把上一轮的成果算成这一
轮的,`addressed` 误判成 true。

抓取规则:

- 入队**之前**先订阅 chat 的 prompt-end 总线 —— 订阅早于入队,才漏不掉与入队
  竞态的 prompt end。
- 入队时抓一次基线。
- 之后每收到一个 `UserMsgID` **不等于**本轮 reply 锚点的 prompt end,就再抓一次
  基线,覆盖上一次的值。
- 自评在**自己**的 prompt end(`UserMsgID` 等于 reply 锚点)读当前保存的基线。

本轮对话从开始到它自己的 prompt end 之间不可能有别的 prompt end(那一轮正在
跑),所以保存的最后一次基线恰好是"本轮开始前"的工作区状态。基线的读写跨两个
goroutine(交付的 goroutine 与 chat 的事件泵),用互斥保护。

### record 的清空时机

`markDelivered`(清空 record:outcomes / plan / findings / contributions / notes,
置 `delivered`)在**承载 findings 的那一轮结束**时才做。排队期间队列里还躺着那份
投递,清早了内容会丢,下一轮也会把这一轮的 findings 再并进来一次。

record 另记着"已入队未投的轮次":一份投递只带它自己那些轮的贡献,已经交出去的
轮次不再重复交。一轮新的 `/review` 与一次 `--continue` 是两轮同一次交付(续跑
补齐的 review 一次交完);两轮新的 `/review` 是两次交付,各带各的。

### 边界

| 场景 | 行为 |
|---|---|
| agent 会话正忙,本轮 review 完成 | findings 入队等待;不产生注入拒绝;card 上写"findings 已排队";settled 结论等那一轮结束才发 |
| agent 会话空闲 | findings 立刻成为 agent 的一轮 |
| 有 group 失败,review 未完成 | 不入队;阶段 1 报失败;消息立刻 settle;`pending` / `unfinished` 事实齐全 |
| 排队等待期间 chat 的 cwd 改变 | 该轮投递被丢弃(chat 层报 "message dropped before it reached the agent");消息 settle 成失败;record 的上下文校验同时让该轮 record 作废 |
| 承载 findings 的那一轮以非干净方式结束 | 该回合自己的失败判决生效(失败粘性,settled 结论报失败) |
| 排队期间 `/review --abort` | 投递从队列撤掉;消息 settle 成中止;findings 留在 record 里,下一次 review 交得出去 |
| 承载 findings 的那一轮永远不结束 | 消息永远不 settle —— 与今天"注入后那一轮不结束"是同一个风险 |
| 两轮 review 连续入队 | agent 收到两份文档,各含各自那一轮的 findings,不重复 |
| 队列里 findings 之前有普通用户消息 | findings 作为屏障独立成一轮,排在用户消息之后投递,锚点仍是 `/review` 的 message id |

---

## 2.11 放弃失败的 group,交付成功的(`/review --submit`)

review 是 fan-out:每个 rule group 一个独立 agent session(§2.5)。一轮 review 里
只要有一个 group 失败,这一轮就**还没完** —— findings 不投出去,等着
`/review --continue` 把失败的 group 捡回来(§2.7)。

但失败的 group 不一定值得再试一次:配额耗尽、握手超时、bridge 挂掉,再试一遍
多半还是那样(2026-12-19 的日志里就有 `429 token plan entitlement exhausted` 与
`handshake timeout after 1m0s` 两类)。这时用户只有两条路:续跑(可能再挂),或者
**重跑整轮 review**(再烧一次 fan-out 的算力)。两条路都不给"就用现在这份"这个
选项 —— 而成功的 group 的 findings 是好成果,不该因为另外两个 group 挂了就一起
烂在记录里。

`/review --submit` 是第三条路:**放弃失败的 group,把成功 group 的 findings 投出去。**

它与 `--continue` 互补,两条收尾路互斥:

| flag | 对失败的 group | 结果 |
|---|---|---|
| `/review --continue` | 续跑一次(用掉唯一一次恢复机会) | 凑齐所有 group 后一起投 |
| `/review --submit` | 放弃 | 就用成功 group 的 findings 投 |

### 怎么走

```text
/review --submit
  ├─ 本 chat 有 review 在跑? → "a review is already running in this chat",结束
  ├─ record = 查本 chat 的 review record
  │    ├─ 没有 / 上下文不匹配 → "no review to submit",结束
  │    └─ 没有失败的 group(这一轮已经跑完) → "the last review was already submitted",结束
  ├─ 放弃失败的 group:dropFailedGroups(record 的 outcome / findings / contribution)
  ├─ 写回 record(失败的 group 永久消失,不再可续跑)
  ├─ 没有成功的 group → "no findings to submit",不投递
  ├─ findings 已经在路上 → "the last review was already submitted",不重复投
  └─ 投递:成功 group 的合并文档 → 走 chat 层的队列投递(同普通 review,§2.10)
       └─ outcome:abandoned = 被放弃的组数,unfinished = "0"
```

`--submit` 是**没跑完的** review 的收尾路:一轮 review 里没有失败的 group 时,它已经
跑完了 —— findings 在 agent 手里或正在路上,再投一次就是同一份文档交两遍。所以
"没有失败的 group" 这一条先于放弃与投递:`--submit` 不接手已经跑完的 review。

这也堵住了与普通交付的抢跑:一轮跑完的 review 在"verdict 行发出"与"findings 入队"
之间有一小段窗口,那段时间里 `--submit` 会抢走同一份文档,让 review 那条消息结算
成失败(见 §2.11 的边界表)。

放弃用的是既有的 `dropFailedGroups`:它正是"把失败的 group 连同它的 findings 与
contribution 一起剔除"的现成实现(record.go)。被放弃的 group 连同它的产出一起
离开这次 review —— 它的 findings 不进合并文本,也不进 findings 表。

**放弃是永久的**:没有"取消放弃"的路。被放弃的 group 不再出现在记录里,
`/review --continue` 之后只会回 `ℹ️ the last review completed — nothing to
continue`。

### 投递走同一条路

`--submit` 不新增投递机制:findings 一样排进 chat 的消息队列(屏障),一样成为
agent 会话的一个回合,锚点一样是 `/review` 这条命令的 message id,agent 忙时一样
排队等着(§2.10)。card 上多一行提醒,写明放弃了几组、剩下几组的 findings 交了:

```text
⚠️ 2 of 6 groups failed and were abandoned — the findings of the other 4 were submitted
```

verdict 行与 findings 表照旧:组数是**记录里剩下的组数**(放弃之后的那几组不再
算数),表里是成功 group 的 findings。card 上的身份行只有 runner 的名字:记录里
没有 run 的 model / session 戳,提交这一轮也没有自己的 run。

settled 结论是那个提交自己的话:`the review's findings were submitted`,有 group
被放弃时补一句 `— 2 of 6 groups failed and were abandoned`。`Data` 里多一个事实
`abandoned`(被放弃的组数),`unfinished` 是 `0` —— 失败的 group 已经不在记录里,
没有东西可以再被捡起。

### 边界

| 场景 | 行为 |
|---|---|
| 本 chat 没有 review 记录 | `❌ no review to submit — run /review first` |
| 记录属于别的上下文(换过对话或工作区) | 同上,旧的丢弃 |
| 本 chat 有 review 在跑 | `❌ a review is already running in this chat` |
| 上一次 review 已经跑完(没有失败的 group) | `ℹ️ the last review was already submitted`,不重复投 |
| 上一次 review 已经交付过 | 同上 |
| findings 已经在队列里(那一轮还没结束) | 同上 |
| 每个 group 都失败 | `❌ no findings to submit — every group failed`;失败的 group 照样被放弃,记录变空,不投递 |
| 被放弃的 group | 永久离开记录:不再出现在失败块,不再被 `--continue` 捡起 |
| agent 会话正忙 | findings 入队等待,不被拒 |
| `--submit` 与 `--continue` / `--abort` / `--agent` / `--global` / `--unset` / `--timeout` 同时给出 | 互斥错误回复 |

---

## 3. 数据流:从 `/review` 到 findings

1. 用户发 `/review [-a|--agent <name>] [-g|--global] [--unset] [-c|--continue] [-s|--submit] [--abort] [-t|--timeout <dur>]`。
2. dispatcher 用共享 lexer(`command.ParseCmdArgs`)解析 args,inline 校验未知 flag、位置参数与非法 flag 组合(`--unset` 需要 `--global`、`--unset` 与 `--agent` 互斥、`--global` 需要 `--agent`、`--continue` 与 `--agent` / `--global` / `--unset` 互斥、`--submit` 与 `--continue` / `--abort` / `--agent` / `--global` / `--unset` / `--timeout` 互斥、`--abort` 与 `--continue` / `--agent` / `--global` / `--unset` 互斥、`--timeout` 与 `--abort` / `--unset` 互斥)。
3. **落全局设置**:`-g` 把 runner 写进 `~/.nightme/config.yaml` 的 `review.agent`,`--unset` 删掉它(`--unset` 不跑 review)。写盘发生在查 chat session 之前——全局设置与本 chat 有没有 workspace 无关;写失败只告警(`⚠️ failed to save review.agent: … — reviewing with <name> anyway`),review 照跑。落盘走 node 级写入,config 文件里的注释 / 未建模的 key / 其它 section 原样保留。
4. 解析 **inject 目标**:当前 chat 的 selected AS(lookup,daemon 重启后自动 spawn)。
5. 解析 **review runner**(4 级):① `-a` / `--agent` → ② 全局 `review.agent` → ③ 当前 AS 的 agent → ④ 都没有 → `❌ no active agent configured. Run /use <agent> first.`。② 里的名字没在 agent 注册表里时降级到 ③ 并告警(`⚠️ review.agent "x" is not a registered agent — using <session agent>`),config 文件里的陈旧名字不会让 `/review` 变成死命令。查 agent 注册表拿 Starter。
6. 解析 **静默阈值**:① `-t` / `--timeout` → ② 全局 `review.timeout` → ③ 内置默认 30 分钟(§2.9)。② 里的值不是 duration(或 config 文件读不了)时告警,用 ③ 继续跑。
7. 启动 goroutine(chat session ctx 派生,run 本身无超时;run 在 goroutine 之前登记,可被 `--abort` 取消):
   1. 接 sink,把 review 的中间事件(思考 / 工具调用)**流式**进 chat(观察用)。
   2. `Starter.Review` → **统一 dispatcher**:
      - 所有 bridge 调 `agent.ReviewDispatch` → `OcrAvailable() ? ReviewWithOcr : ReviewWithPrompt`。
      - Agent 自带的 review 子命令(`claude -p code-review` / `codex review` / `cursor-agent -p /review-bugbot`)不在 `Starter.Review` 路径里触发——用户直接在 chat 发 slash command,nightme 透传给底层 agent。
   3. **本轮结果并进 record**:每个 group 的最新状态、每个成功 group 的输出、还没交付的 findings 都攒进这个 chat 的 record(§2.7)。
   4. **交付判定**:record 里所有 group 都成功了吗?有没成功的 —— 这一轮**不交付**:card 上给 plan 行 + 未完成口径的 verdict 行(`⚠️ review · 1 of 2 subagents done · 1 finding so far`)+ 失败块 + 续跑提示,**不交给 agent、不出 findings 表**。都成功 —— **交付一次**:`FormatReviewMessage` 包前缀(workspace + runner 标注,让主 agent 知道"这是谁跑的 review";run 级备注——比如这次补写了 `refs/remotes/origin/HEAD`——也进前缀),合并文本从 record 重建,排进 chat 的消息队列(屏障),成为 agent 会话的一个回合(主 agent 对照当前工作区核实 findings 并修好该修的项),**不发 channel**。agent 忙时 findings 在队列里等着,不忙时立刻成为一轮(§2.10)。channel 上看到的是 plan 行 + thread 里每组一条 findings + verdict 行与其下**一张** findings 表(§2.5.5)。交付前还有一道**上下文闸**:chat 在 review 跑的时候换了对话或工作区,findings 不交出去 —— 它们属于另一个上下文(§2.7)。
8. Handle 立即返回 `Consumed=true`。readpump 继续,dispatch worker 释放,用户可继续发消息。findings 异步到达;全局设置的回执(写入确认 / 写失败告警 / 降级告警)随本条命令的 reply 一起发出,先于 findings 到达。

`--continue` 走另一条路:查本 chat 的 review 记录(记录属于别的上下文就当没有)→
本 chat 有 review 在跑就拒绝 →
挑出"失败且还有恢复机会"的 group(有 session id 的续跑,只有 prompt 的重跑)→ 用记录里
的 agent(不走四级 runner 解析)和记录里
的 workspace 跑 `agent.ContinueReviewJobs` → 本轮结果并进 record → 交付判定与
`/review` 完全一样:还有 group 没成功就 pending(不交付),否则把**整次 review**
(先前成功的 group + 这次续跑的 group)一次交付:合并文本从 record 重建、包
`FormatReviewMessage`、排进 chat 的消息队列;channel 上是这次续跑的 plan 行 + thread 里每组一条
findings + verdict 行与其下一张 findings 表(§2.7)。续跑结束后,记录里那些 group 的
状态换成这次续跑的结果,所以第二次 `--continue` 无事可做。

`--abort` 走第三条路:查本 chat 正在跑的、还能停的 run → 取消最新那个 run 的 ctx
(带中止哨兵)→ 那个 run 的 fan-out 解开,它的 agent session 被关掉 → 被中止的 run 报
`cancelled`、在自己的消息上发一条中止通知、不发 verdict 也不把 findings 交给 agent;
已经入队的投递从 chat 的队列里撤掉;它写下的 record 让停掉的 group 还能
`--continue`(§2.8)。

`--submit` 走第四条路:本 chat 有 review 在跑就拒绝 → 查本 chat 的 review 记录
(记录属于别的上下文就当没有;已经交付过就当没有可投的)→ 放弃记录里失败的 group
(`dropFailedGroups`,永久)→ 把成功 group 的 findings 按普通 review 的那条路交出去:
合并文本从 record 重建、包 `FormatReviewMessage`、排进 chat 的消息队列,card 上多
一行"放弃了几组"的提醒(§2.11)。它不跑任何 group:不选 runner、不读全局 runner、
不需要 timeout。

---

## 4. 隔离与生命周期

- **session 是隔离机制**:每 group 一个独立 agent session(独立进程 / 独立 session id),独立 context 窗口。review 推理(可烧数万 token)不污染主 chat。
- **多 job 各自独立 context**:大 changeset 按 rule group 拆的每个 job 都是独立 fresh session——不共享 context、不累积,防爆。区别于"同进程多轮 + /new reset"的弱隔离(依赖 agent reset 彻底),fresh session 是 OS 级强隔离,零信任。
- **prompt 走管道**:group prompt 经 session 的协议管道送达 agent,不占 argv(见 §2.5 传输层)。管道无长度上限,大 changeset 的 group prompt 不会撑爆 spawn 参数。
- **run 本身没有超时**:review 没有 wall-clock 上限——它跑到用户中止或 chat session 的 ctx 被取消(daemon 关闭)为止。大 changeset 的 review 本来就可能跑很久,与其被一个固定的帽子截断,不如让用户自己决定什么时候停(`/review --abort`,见 §2.8)。每个 group 另有静默阈值(§2.9):卡死的 subagent 会被单独关掉,不会把整个 run 拖死。
- **ctx 派生**:goroutine 用 chat session 的 ctx 当 parent。chat 的 ctx 被取消(daemon 关闭走 `ResetContext`)→ 所有 review session 关闭 → goroutine 退出。无 orphan。run 的 ctx 是 `context.WithCancelCause(cs.Context())`:用户中止装的是哨兵原因(§2.8),ctx 被取消装的是父 ctx 的原因,两者在 `context.Cause` 上分得开。
- **多 reviewer 并行**:多个 `/review --agent` 并发,各自独立 session,findings 全交给同一个 AS(各自排进 chat 的消息队列)。用户体验:多条 review 接连出现,然后一次"fix"。
- **续跑同样是 session 隔离**:resume 打开的是 agent 侧同一个 session(新进程 + 老 session id),agent 的上下文延续,主 chat 上下文依旧不被污染。
- **sink vs deliverable**:sink 是观察用(流式中间事件),`FormatReviewMessage` 文本是给主 agent 的输入。两者不冲突:findings 在 channel 上只出现一次(thread 里每组一条),合并全文只在主 agent 的上下文里。
- **一轮 run 不是一次交付**:一轮 run 结束只是把结果攒进 record;交付发生在"所有 group 都成功"的那一刻,一次交付、一张表。pending 阶段 channel 上只有 verdict 行与失败块,没有 findings 表 —— 表是这次 review 的完整报告,半张表会被当成结论。

---

## 5. 设计原则

1. **agent-delegated** —— nightme 自己不调 LLM,review 推理交给现有 agent。ocr 委托模式符合这点(ocr LLM-free,工程产出喂 agent)。
2. **ocr 不是 bridge** —— ocr 是狭义 agent(只 review,不能 chat / Edit / `/use`)。塞进 agent 注册表扭曲 bridge 语义(bridge = 通用编码 agent)。ocr 是被调用的外部工具(类 git)。
3. **统一 dispatcher** —— 所有 bridge 走 `agent.ReviewDispatch`,二选一(`OcrAvailable() ? ReviewWithOcr : ReviewWithPrompt`),行为跨 agent 一致。Agent 自带 review 子命令(如 `claude -p code-review` / `codex review` / `cursor-agent -p /review-bugbot`)用户直接在 chat 发 slash command,nightme 透传给底层 agent——不再走 `Starter.Review` 特殊路径。
4. **优雅降级** —— ocr 缺失 → `ReviewWithPrompt` 走 Go 复刻路径(`precomputeReviewWithBuiltin` 用 3 个 git 来源 + 合成 builtinGroup 模拟 ocr 的产出形状),不报错不阻塞;ocr 在但 preview 失败 → Go 端枚举兜底。review 在任何环境可用,只是 file-list 精度低一档(Go 启发式 vs ocr FileFilter)。base 分支定不下来不降级成"没有 diff":那是"没看",不是"没东西可看",所以报 `ErrBaseUnknown` 并给出修复命令。
5. **交付回合核实并修复** —— reviewer 只产出 findings。主 agent 收到 findings 后对照当前工作区核实,用原生 Edit 修好该修的项,不 commit、不 push。
6. **`--agent` 不切 AS** —— runner 是一次性 spawn,findings 回当前 AS。不同 reviewer,同一 chat。
7. **独立 context 分 bundle(code-driven)** —— 大 changeset 按 ocr rule group 拆多 job,每 job 独立 fresh session(强隔离,不累积)。这是 ocr smart bundling 的 code-driven 等价——用 ocr 的 rule groups 做分组边界,各 job 的 session 各自独立,不是 ocr 端到端的重 multi-agent 机器。
8. **全局 runner 是机器级单键** —— `review.agent` 只有全局一档,没有 repo scope、没有环境变量 override:一个键只要一个 source of truth。落盘走 node 级写入,用户 config 里的注释 / 未建模的 key / 其它 section 原样保留;config 解析失败时不覆写文件。

---

## 6. 不做的事(边界)

- ❌ 把 ocr 当 bridge / 进 agent 注册表 —— 它是被调用的外部工具。
- ❌ 在 `Starter.Review` 里再分 native / non-native 分支 —— 所有 bridge 必须走 `agent.ReviewDispatch` 同一入口,行为一致。Agent 自带 review 子命令由 chat 层透传。
- ❌ 把 ocr 端到端(`ocr review`)设为默认 —— 需配 ocr LLM、双配置,留 opt-in(`--engine ocr`)。
- ❌ 引入 ocr 端到端的**重 multi-agent 机器**(ocr 自己的定位 / 反思 / 多 bundle 子 agent)作默认 —— 那是 ocr 端到端跑、依赖 ocr 自己的 multi-agent;我们的 code-driven 拆 job **不是**这个(用 ocr 的 rule groups 只取分组边界,各 job 的 session 各自独立 context,定位 / 反思仍由 host agent 自己做)。两者本质不同,不冲突。
- ❌ 同进程多轮 + `/new` reset 池化(跨调用复用)—— 破坏 session 强隔离不变量(#2),`/new` 是弱隔离(依赖 agent reset 彻底),且 review 非高频收益不抵。省 spawn 只在单次 /review 内(瞬态多轮),不跨调用池化。
- ❌ 开 `--fix` / `--post` flag —— 交付回合已经要求主 agent 核实并修复 findings;`/review-comment` 不在这条命令里。
- ❌ 把 review 的续跑状态落盘 —— 状态只活在 daemon 进程内存里,按 chat id 隔离(§2.7)。
- ❌ 破坏 `--agent` 不切 AS 的语义 —— ocr 委托模式 findings 仍交给当前 AS,主 agent 仍能用原生 Edit 工具 fix。
- ❌ 给 review runner 加 repo 级 override / 环境变量 override —— 全局单键已经够用,多一档就多一个 source of truth。

---

## 7. 相关

- [feat/F-review.md](./feat/F-review.md) — v9 原始设计稿:flag 取舍、多 reviewer 并行风险评估、`--agent` 不切 AS 的论证。
- [feat/F-review-ocr-fusion.md](./feat/F-review-ocr-fusion.md) — ocr 融合的可行性论证、二选一机制的落地计划、风险与待验证项(双配置 / 跨平台 / prompt 膨胀等)。
- [flow/three-layer-sync.md](./flow/three-layer-sync.md) — ChatSession → AgentSession → Conversation 三层,`/review` 跑在这之上。
- [SPEC.md](./SPEC.md) §1 — 七个逻辑组件、不变式。
