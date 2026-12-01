# 07 目录规则与通知策略

负责 `internal/rules/`、命令解析与规则存储。依赖 00、02；规则是领域函数，目录和时间边界适合参数化测试。

当前实现边界：目录物理匹配 / 注册工作树规则、严格目录命令解析和 host/app 隔离持久化、通知 `Policy` 计算、严格 `/notify at` 解析与纯更新函数、通知规则 revision 持久化已实现。默认初始化不会覆盖用户已有的 off / snooze / quiet，deadline 使用 UTC RFC3339Nano，不因重启延长。completed / failed 的首次提醒资格、历史策略审计、发送前策略与群成员核验、载荷冻结、送达去重和不确定结果恢复已接入多会话运行时，并通过自动测试。目录与自己的通知命令已接入新版 serve 的原子命令 / 回复日志；候选服务的 mute、通知命令、多群静默和重启恢复已实际确认，见[集中验收](12-live-acceptance-handoff.md)。needs_user 也已有持久提醒日志，但新事件资格仍存在下述原生时间证据限制；旧 M0 listener 不具备本页新增命令。详见[实现与只读证据](../records/m1-history-sync-and-rules-2026-10-12.md)、[运行时整合进展](../records/m1-runtime-and-m2-inputs-2026-10-12.md)、[接收器与通知出站进展](../records/m2-receiver-and-notification-delivery-2026-10-12.md)、[正式服务整合进展](../records/m2-service-and-task-controls-2026-10-12.md)和[待处理提醒进展](../records/m3-setup-and-request-reminders-2026-10-12.md)。

命令确认回复已有持久限流恢复。等待期间继续执行其他命令；旧的 off / mute 回复到期只投递原结果，不回退后来 on / unmute 设置，也不新增 stop / continue 操作。原文关系保持引用原命令，unknown 不盲重发。当前开发 schema 为 21，隔离证据见[限流投递进展](../records/m3-rate-limit-delivery-2026-10-12.md)。

## Codex 兼容性私聊提醒

共享连接或某项功能实际返回明确的协议不兼容证据时，机器人使用 `access.owner_open_id` 发一张私聊卡，说明实际 App Server 版本和受影响的功能。历史验收版本只供诊断参考。提醒属于服务状态消息，使用部署所有者的私聊入口。任务群的 `/notify at` 策略只控制群内任务提醒。

提醒以部署、应用、所有者、实际版本和功能为键持久去重。重连和服务重启继续使用同一条投递记录。明确限流时按已有投递规则延迟，结果不确定时保留 unknown，待取得确认依据。普通断线和业务拒绝沿用各自的反馈。

## 目录命令与匹配

```text
/mute-dir /absolute/project
/mute-dir /absolute/project --recursive
/unmute-dir /absolute/project
/unmute-dir /absolute/project --recursive
/mute-dir list
```

默认 mute/unmute 只增删**精确规则**；带 --recursive 只增删该路径的递归规则。两条可以共存。删完仍被其他祖先规则覆盖时，反馈卡列出实际命中的规则，不能写“已恢复自动建群”。

目录须位于本远程主机、使用绝对路径且存在。clean + realpath 解析符号链接后持久化；比较使用 path relative / 路径段边界。递归命中规则路径本身及所有子孙，`/repo/a` 不命中 `/repo/abc`。路径作为数据处理，不拼到 shell 字符串执行。

目录规则反馈和列表中的 home 前缀按 [08 路径展示规则](08-cards-and-actions.md#视图与布局契约)缩为 `$HOME`；持久化与规则匹配继续使用规范化的完整路径。命令输入仍须为绝对路径，不展开 `$HOME` 或其他变量。

worktree 候选包含 actual cwd 与可核验的 original project root。allowed_roots 允许其实际目录或项目根；mute 命中任一可信路径时禁止自动建群。不能因为 worktree 放在另一个临时根就绕过项目 mute。

规则只作用于**未来自动建群**：已绑定会话继续同步，显式 /bind 和二期主动创建不受 mute 阻止。解除规则不重新给静默期的历史会话建群。反馈明确显示远程主机、精确/递归、作用范围和当前匹配原因。

## 通知命令

```text
/notify at off
/notify at on
/notify at snooze 2h
/notify at until 2026-10-11 09:00
/notify at quiet 23:00-08:00
/notify at quiet off
/notify at status
```

规则按 `(app_id, open_id)` 保存，跨本部署全部任务群生效。接收用户只能修改自己的设置；操作者维护通知目标列表。默认 enabled=true、没有 snooze、每日 quiet 关闭，时区 Asia/Shanghai；安装向导可推荐 23:00–08:00，须明确写入用户选择。

| 操作 | 写入行为 |
| --- | --- |
| off | enabled=false；保留其他规则 |
| on | enabled=true、清除当前 snooze；保留每日 quiet |
| snooze 2h | 记录绝对恢复时间；不自动解除长期 off |
| until 时间 | 使用用户时区解析未来时间，保存 UTC；过去/歧义时间报错 |
| quiet 时间段 | 保存本地 HH:mm 和时区；支持跨午夜 |
| quiet off | 仅删除每日 quiet，不清除 off / snooze |
| status | 显示全部规则、当前抑制原因、适用范围与恢复时间 |

例如长期 off 时再 snooze，反馈明确“仍长期关闭，两小时后不会自动恢复”。quiet 采用左闭右开区间：23:00 生效，08:00 结束；起止相等拒绝并建议 off 表示长期关闭。时间使用 IANA 时区，规则持久化后重启不延长 snooze。

## 提醒决策与送达

默认只有 completed、failed、needs_user 三类新事件具备提醒资格；人类镜像、token 增量、普通进度不 @。同一事件对同一用户的通知键唯一，状态变化与内容更新不能重复提醒。

最终回复使用本轮首条输入的归属。飞书发起的轮次只 @ 该输入收据记录的发送者，包括通过群级授权获得输入权限的成员。Codex App 或 CLI 发起的轮次沿用 `[notifications].target_open_ids`。同一轮的后续追加输入不改变提醒对象。旧飞书收据缺少发送者时只同步正文。非默认提醒对象首次通过飞书提交输入时继承部署的默认通知策略，已有个人设置继续生效。

任一长期 off、snooze、每日 quiet 命中就抑制。事件产生并安排通知时记录每个目标是否具备资格；quiet 期间被抑制的通知标 suppressed，不放进“稍后提醒”队列。真正发送前重新判断当前策略和群成员可达性，任何新抑制规则立即生效。

重连与旧历史绑定的补齐不新建 @；首次自动绑定的新任务依 05 的 completedAt 规则单独判定。已持久安排但尚未发送的新通知，发送时若命中免打扰则终止该次提醒，不能等待休息时间结束再补发。正文继续投递。这样关闭 @ 不丢上下文，也不会在早上集中补提醒。

限流或离线等待若跨过整个静默窗口，恢复时仍终止旧提醒；不能仅检查“现在允许 @”。发送前按策略审计 revision 分段核验从首次事件至今的全部等待区间，覆盖 off→on、已到期 snooze 与后来移除的 quiet。固定 quiet 按 IANA 时区实际 offset 分段计算，兼容 DST gap / fold，不逐分钟或逐日扫描。缺失策略历史保守抑制；正文继续投递。

所有 @ 由 03 的结构化 mention 生成；AI 文本里带类似 mention 语法不能自行触发提醒。关闭机器人的 @ 不改变飞书客户端对普通群消息的通知设置，卡片反馈应准确说明。

开发版 needs_user 只保存审批 / 问答的路由身份、方法、时间和状态，不保存命令、问题或答案，不在飞书代答。每个符合资格的请求至多发送一张引用该轮人类输入的固定提醒卡；成员不可核验或任一时间策略抑制时终止该次提醒，不留到早上补发。重连先清除当前代际确认状态，等待真实请求重放和完整历史核验；未知发送结果冻结。

needs_user 的明确限流已有 schema 15 持久恢复：暂停时先进行本地资格清理，不读取群成员；到期重新读取成员，再在事务内核验请求、时间和策略，保存新 attempt 后才回复原输入。RPC 期间请求已解决，则被明确拒绝的提醒不会重新进入发送队列；已有 dispatching / unknown 保持待核验。

0.162.0 请求通知不含原始发生时间，不能仅凭重连后的接收时间区分旧请求与新请求。当前只承认有本代际真实新会话出生证明的首轮，或 startedAt 严格晚于首次历史核验秒的后续新轮。此前已执行的轮、同秒边界和证据不明请求仍显示“回 App 处理”，但保守抑制新的 @；此限制与真实审批 UI 验收仍需解决 / 明确验证，不能宣称全部 needs_user 场景已经覆盖。

## 验收

1. 精确/递归、前缀碰撞、符号链接、worktree、叠加规则与解除后的反馈正确。
2. 非操作者不能修改目录；接收者可关闭自己的 @，不能替别人开关。
3. 23:00、00:00、07:59、08:00 四个边界与重启后的 snooze 正确。
4. off + snooze + quiet 组合，以及 on 仅清 snooze、保留 quiet 的结果正确。
5. 多群同时完成只提醒允许的用户；限流待发期间用户 off 后不再 @。
6. quiet 期间正文同步，结束后没有积压 @；历史补齐无提醒。
