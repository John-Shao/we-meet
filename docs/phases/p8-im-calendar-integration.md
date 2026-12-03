# P8 — IM 会话内日历 / 快速约会 + Android 日历视图补齐（对标飞书）

> 状态:**已上线,实测通过(2026-07-20)**。三里程碑:M1 Web → M2 Android → M3 变更推送;
> 后续 UX 修正:选择成员/列头对齐(web `4acc747c`+`08c14ed9`,android `82ca460`);
> 日程卡片=组织者气泡+可转发,SYSTEM 变更卡保持居中(web `02479d2a`+`462192a0`,App 端原生已如此);
> 在消息列表提醒日程(对标飞书,双端列表首项入口+日程提醒页+倒计时角标+开关,弹窗暂缓:
> web `0dff7da5`,android `aba4208`,后端零改动;入口是列表第一个元素、随列表滚动可推出
> 屏幕而非固定置顶,web 结构天然如此,android `0132fd3` 移入 LazyColumn 首 item)。
> 日历设置(对标飞书设置页的可落地子集,纯客户端本地存储,后端零改动:web `089a13a8`
> 日历页齿轮→弹窗,android `037a5f3` 日历 tab 齿轮→设置页):①在消息列表提醒日程开关
> ——收进设置解决「关掉后无处重开」死锁(提醒页开关保留,双入口同一存储);②每周的
> 第一天(周一默认/周日,作用于 web 主网格+迷你月历、android 月网格+日视图日期条);③日程
> 默认时长(30/60/90 分钟,默认 60);④默认提醒时间(新建表单预勾提前量,默认 10 分
> 钟)。飞书其余设置项(工作时间/时区/邮件同步/拒绝日程系列)无对应功能
> 支撑不做假开关;「默认提醒时间」若要影响后端 IM 提醒推送时机需 per-user 服务端存储,
> 本轮仅作用于新建表单,列为后续。
> 设置收敛(约定:所有设置集中在用户设置,模块内齿轮只是指向同一处的快捷入口):
> web `10bf6b68` 日历设置并入系统设置弹窗(AppRail 我的→设置)新增「日历设置」节,
> 弹窗开关走全局 systemSettingsStore(valtio),日历页齿轮 = openSystemSettings('calendar'),
> 独立 CalendarSettingsDialog 已删;android `d15b6d7` 设置总页(我的→设置)聚合
> 「会议设置/日历设置」入口行,会议 tab/日历 tab 齿轮与之指向同一路由页。
> 会中设置弹窗(SettingsDialogExtended,LiveKit 房间内设备/转录设置)依赖房间上下文,
> 保持独立不并入。
> web 会议设置节(对齐 App,`b24f9e3f`):视频编解码 H.264/VP8/VP9(默认 vp9 保持原
> 写死值,存 userChoices 同套 localStorage,进房 publishDefaults 跟随,下次入会生效);
> 会议页侧栏标题行齿轮 = openSystemSettings('meeting') 快捷入口;Web 不提供 H.265
> (浏览器编码不支持,App native SDK 才有)。
> 日历设置第 5 项:降低已结束日程的亮度(对标飞书,默认开,web `a702ab14`,android
> `5616101`):结束早于当前的日程块降透明(web 主网格 opacity 0.45,android 日/三日
> 时间轴 + 日程/月视图卡片 alpha 0.5;与取消态删除线样式相互独立)。
> 编辑增删参与者(backend `6fb3ddf4`,web `657ca190`,android `2ec8801`):PATCH
> ``attendee_ids`` 语义升级——缺省不动(兼容),传列表=**全量同步**(新面孔补建
> attendee+room member,不在列表的删行并移出 room,组织者恒保留);变更卡片协议加
> 可选 ``removed_count``(老客户端忽略,badge 文案通用不受影响)。双端编辑表单对
> **非重复日程**预填既有参与者并放开增删;重复日程编辑不展示不传(服务端三选路径
> 本就剔除该字段)。后端测试 3 例新增,calendar 相关 22 过。
> web 日程详情补齐(对齐 App,`6008c98e`):详情弹窗新增参与人列表(RSVP 状态图标
> ✓/✗/? 同 App 映射 + 组织者标签,超长区内滚动)。
> 视频会议页详情面板(对标飞书,web `6f5e5e17`):预约/历史会议列表点行 → 右侧
> ResizablePanel 详情面板(标题/时间/会议号+复制/链接+复制/进入会议/查看纪要
> [历史]/删除),行内按钮与 ⋮ 菜单移除、行改纯选中;历史行不再直跳纪要页。
> App 端对齐(android `d679b6a`):预约会议行 → 新预约详情页(ScheduledDetailScreen,
> 列表数据经路由直传零请求,进会/复制会议号与链接/删除收于此);历史详情页补顶部
> 「进入会议」+ 右上删除(确认后服务端删房+清本机记录);两列表长按删除移除
> (DeletableRow 删),行为纯点击进详情;进行中的历史行保持直接重进会议。
> 实测修正(`fd7be621`):编辑态忙闲条误报——原参与者必然在该日程自身时段「忙」;
> freebusy 加可选 ``exclude_event_id`` 剔除正在编辑的日程,编辑对话框传之。顺带修
> recurrence 测试时间炸弹(系列基准日/UNTIL 硬编码 2026-07-20,过期后 edit/delete
> 按真实 now 划分历史场次致 4 例假失败;改「当前+30 天」动态基准),38 测试全过。
> 性质:**只扩展不修改**。日历本体(P2)与 IM 富消息管线(P7)全部复用,不动 duo-im-server 服务端。
> P1-7 邀请—回复—变更通知闭环(2026-08-11):来源会话继续承载上下文卡片；
> 日程助手固定私聊补齐个人邀请、RSVP 回复、变更、移除与取消通知。无来源日程
> 同样具备个人生命周期通知，但提醒仍只进入消息列表的聚合入口，不发送私聊。
> P1-8 权限与参与人能力闭环(2026-08-12):Web/Android 新建与编辑表单开放
> 私密日程和必选/可选参与人；写接口新增结构化字段
> ``attendee_entries=[{user_id, role}]``，旧 ``attendee_ids`` 继续可用。
> 私密日程的非参与者凭 event id 读取时只得到时间窗和 ``details_redacted=true``，
> 标题、描述、参与人、组织者、会议室与入会信息由服务端清空；来源会话创建、
> 变更、取消卡及提醒同样不泄露标题和人员信息，真实参与人的日程助手私聊保留
> 完整详情。组织者的 RSVP 固定为接受，接口拒绝组织者自行改为拒绝/待定。
> 外部参与人已经从“日历直接填邮箱”纠偏为“通讯录先建立双向真实账号关系，再进入
> 日历、IM 和会议协作”；现状、协议、安全边界与后续二维码/组织治理蓝图统一见
> [P1b 外部联系人](./p1b-external-contacts.md)。

## 1. 背景与需求

对标飞书,支持在私聊/群聊会话中快速查看日历与创建日程:

1. **会话内一键约会**:私聊右上角「查看日历」/ 群聊「群成员日历」,侧边直接展示双方 / 全员忙闲时间轴,拖动空白时段就能新建日程,不切页面。
2. **日程消息互通**:创建完成自动向会话发送日程卡片;改时间 / 增减参会人实时推送变更提醒。
3. **群成员批量排期**:一键查看全员忙闲,自动筛选所有人都有空的时段。
4. **App 端视图补齐**:日历 tab 提供日程(默认)/日/三日/月视图；三日视图为从当前日期开始的连续三天。

## 2. 现状盘点(全部已核实)

| 能力 | 现状 | 出处 |
|---|---|---|
| 日历模型/CRUD/RSVP/重复/提醒 | ✅ P2 完整 | `core/models.py` CalendarEvent/EventAttendee;`core/api/calendar.py` |
| 忙闲端点 | ✅ 已有 `GET /calendar-events/freebusy/?attendee_ids&start&end`,组织隔离、31 天上限、**仅重叠**区间合并(首尾相接保留边界,`4a204e8f`)、跨组织 id 静默丢弃、不泄露标题 | `calendar.py` freebusy action |
| IM uid → we-meet 用户 | ✅ `im/users/resolve` 返回 `{id(UUID), name, avatar}`;Web `resolveImUsers`、App `ImUserInfo.id`/`GroupMemberUi.userId`/`peerUserId` 均已解析好 | `core/api/im.py` resolve_users |
| IM 自定义消息类型 | ✅ `content_type` 透传(P7),已有 image/quote/file/recall/reaction/call-log/group-call 等先例 | `docs/phases/p7-im-rich-messages.md` |
| 后端向会话发消息 | ✅ duo-im-server admin client + `_post_system_message` 基建 | `core/api/im.py` |
| Web 日历页 | ✅ react-big-calendar,默认周视图且始终显示周末,点格建日程;CreateEventDialog 支持 initialStart/End | `features/calendar/` |
| App 日历 | ✅ 日程/日/三日/月视图、时间轴与忙闲对比 | `ui/calendar/` |
| IM 会话内日历入口 | ❌ 双端均无 | — |

## 3. 线上协议:event-card 消息(v1)

`content_type = 'event-card'`(kebab-case,与 call-log/group-call 一致;**双端与后端统一用此值**)。body 为 JSON 字符串:

```jsonc
{
  "v": 1,
  "kind": "created",              // created | invited | time_changed | attendees_changed | organizer_changed | removed | cancelled | rsvp_changed
  "event_id": "uuid",             // 必填;缺失则卡片不可点
  "title": "项目周会",
  "start": "2026-07-21T02:00:00+00:00",   // ISO-8601 UTC,渲染端转本地
  "end":   "2026-07-21T03:00:00+00:00",
  "all_day": false,
  "attendee_count": 5,            // 以后端返回体 attendees 数为准(跨组织 id 会被静默丢弃)
  "organizer_name": "彭伟",
  "old_start": "…", "old_end": "…",       // 仅 time_changed
  "added_count": 2,                       // 仅 attendees_changed
  "removed_count": 1,                     // 仅 attendees_changed
  // kind=organizer_changed 时 organizer_name 即新组织者
  "recurrence_scope": "following",       // 可选:one | following | all
  "responder_name": "李雷",               // 仅 rsvp_changed
  "rsvp_status": "accepted"              // accepted | declined | tentative | needs_action
}
```

容错约定:JSON 解析失败 → Web 灰气泡「[日程]」/ App 落 Unsupported;`kind` 未知按 created 渲染;时间字段非法只显标题。

**职责边界:**来源会话中的 `created` 卡仍只由客户端在创建成功后发送，避免升级期间
双发；后端发送来源会话的变更/取消卡，并通过日程助手固定私聊发送个人生命周期卡。
创建时每位非组织者参与人收到 `invited`；参与人回复后组织者收到 `rsvp_changed`；
现有参与人收到改期/参与人变化，新增者收到 `invited`，移除者收到 `removed`，取消时
参与人收到 `cancelled`。重复日程一次用户操作只发一张卡，`recurrence_scope` 标明范围。
组织者转让发送 `organizer_changed`：新组织者与现有参与人收到个人生命周期卡，来源
会话只发一张；系列转让固定 `recurrence_scope=all`。发送身份从转让完成后的新组织者
开始，继续复用组织者 → 日程助手 → SYSTEM 的既有降级策略。
新字段和新 kind 均为加法协议；旧客户端仍可按普通日程卡降级展示。

**发送者身份规则(P8-UX)**:
1. 组织者仍在会话内 → 提醒、变更和取消卡以**组织者 IM 身份**严格发送;
2. duo-im-server 明确返回 `sender_not_member` → 由内置「日程助手」加入来源会话并补位发送;
3. 日程助手失败或组织者 UID 无法解析 → 最终以 **SYSTEM** 发送。普通网络/5xx 不当作退群，不冒充日程助手；提醒保留未处理状态供下轮重试。

**提醒投递收敛(P8-UX)**:提醒任务只扫描带 `source_conversation_id` 的日程并回原会话发送，
不再创建一次性提醒群，也不降级到 Room 会议群。无来源日程完全交给双端消息列表的
「日程提醒」入口。已存在的一次性提醒群不自动回收，手动删除会话即可。

### 提醒行为(2026-08-11 收敛)

**① 无来源会话的日程不发送 IM 提醒。** 它们的定时提醒只进入双端消息列表的
「日程提醒」入口；即使已有 Room 会议群也不投递，避免把会议群和日程来源混为一谈。
邀请、回复、变更、移除和取消属于生命周期通知，仍通过日程助手个人会话送达。

**② 「提前 N 分钟」以前不驱动那个入口。** 列表入口的倒计时角标窗口曾经是写死的
60 分钟,与日程的 `reminders` 字段毫无关系 —— 于是对上面①那类日程,用户设的
提前量**没有任何可观测效果**:界面收下了这个设置,然后什么都不做。
已修:双端角标改读日程自己的最大提前量(`countdownWindowMinutes`),口径与服务端
`_lead_minutes` 对齐,没设则退 60 分钟兜底(那是兜底窗口,不是「默认提醒时间」)。

**③ `reminder_pushed_at` 曾经答不出「到底发没发」。** 结果另存
`CalendarEvent.reminder_outcome`(`delivered` / `no_conversation` / `refused`)——
新任务只写 `delivered` / `refused`；`no_conversation` 仅为历史数据保留。瞬时失败不写
完成时间。查「为什么没收到提醒」时，这是第一个该看的字段。

> **排查口诀**：`no_conversation` 是升级前的历史处理结果；`delivered` 表示组织者、
> 日程助手或 SYSTEM 至少有一个成功投递；`refused` 表示来源会话永久失效。

## 4. M1 — Web 会话日历抽屉 + 日程卡片(后端零改动)

新增:
- `features/im/components/ConversationCalendarPanel.tsx`:右侧抽屉(复用 ImRoute rightPanel 槽位)。日期条 + 纵向时间轴(00-24h,默认滚到 09:00,工作时间外置灰)+ 一人一列忙闲 + 拖/点选(30min 吸附)+ 底部空闲判定 + 群聊建议时段 chips + 内嵌 CreateEventDialog;创建成功 `client.sendText(cid, body, {contentType:'event-card'})`。
- `features/im/components/EventCardMessage.tsx`:卡片气泡(参照 group-call 卡样式)。
- `features/calendar/utils/freeSlots.ts`:共同空闲纯函数(30min 网格 → 全员空闲极大段 → 60min 候选窗(不足降 30min)→ 评分取互不重叠 top3;今天过滤 now+15min 之前;`isRangeFreeForAll` 用原始区间免吸附误差)。
- `features/calendar/components/EventDetailHost.tsx`:按 id 拉取 → 现有 EventDetailDialog;404/403 →「日程已取消或不可见」;organizer 提供「去日历中编辑」(不搬 EditScopeDialog 进 IM)。

小改(全部 additive):fetchCalendar.ts(+fetchCalendarEvent)、calendar/index.ts(barrel 导出跨 feature 入口)、ChatPane.tsx(header 日历按钮 + viewEventId 详情宿主 + snippetOf)、MessageItem.tsx(event-card 分支转发)、ImRoute.tsx(rightPanel 'calendar' 分支 + previewOf「[日程]」)、CreateEventDialog(+initialSelected 初值 prop)。

i18n:`locales/{de,en,fr,nl,zh}/im.json`。

## 5. M2 — Android 视图补齐 + IM 集成

**四视图**:新 `ui/calendar/views/` 包 —— CalendarViewMode(AGENDA 默认)/ViewSwitcherSheet/AgendaView(周分组 sticky「第N周」+当天红线+头尾翻月,不做无限流)/**TimeGrid 可复用四件套**(TimeBlock/HourRail/NowIndicator/TimelineScaffold:Canvas 画格线 + 自定义 Layout 摆块 + verticalScroll)/DayTimelineView/WeekTimelineView(HorizontalPager 翻周)。CalendarViewModel 仅 +viewMode;数据复用 ±1 月窗口。

**忙闲对比页**:`FreeBusyCompareScreen`(单聊/群聊共用;freebusy results 缺席的列=跨组织 → 置灰「日历不可见」且不参与判定);点空白 → 1h 选段(±30min 微调)→ 底部确认条(「所有参与者都有空 / N 人忙碌」)→ 预填创建。`CalendarApi/CalendarDtos` +freebusy;`AppNav` +FREE_BUSY 路由(ids/title/srcCid)。

> **UX 修正(2026-07-20,用户复核飞书截图后)**:① 头像列头在表格内与该列
> 严格对齐(TimelineScaffold 新增 columnHeader/minColumnWidth,列头与网格
> 共享同一横向 ScrollState);② 列宽弹性但有下限(约一屏 4 列),列多时
> **列头 + 网格整体横向滚动**;③ 成员筛选不再用头像行点选 —— 右上角
> 「选择成员」进独立选择页(搜索 + 圆形勾选 + 底部「已选 N 人/确定」),
> **默认全选**、「我」恒选。Web 抽屉同步:右上角选择成员弹窗,列按勾选集
> 过滤(列头/网格本就在同一横滚容器,天然满足 ①②)。

**CreateEvent 预填**:路由参数方案(startSec/endSec/attendeeIds 可选 navArgument,既有调用零变化),屏内 DirectoryApi 补全身份。

**IM 集成**(feature-im 只加回调与渲染分支,接线全在 AppNav,照抄 onOpenInfo 模式):单聊设置页 +「查看日历」行;群设置页新增「群应用」宫格(首期 1 项「群成员日历」);MessageContent +EventCard sealed 子类(**匹配 'event-card'**)+ EventCardBubble + previewText「[日程]」;创建成功 best-effort 回发卡片。

## 6. M3 — 变更推送(后端)

- `CalendarEvent.source_conversation_id`(CharField 64, blank, default "")→ **迁移 0062**；serializer write_only。仅创建时可写，创建前用调用者自己的短期 IM token 拉取 roster 验证成员身份；非成员/会话不存在返回 403，无法验证返回 503，且不落库。
- `core/services/calendar_im_notify.py`:来源会话内提醒/变更/取消共用组织者 → 日程助手 → SYSTEM 的发送策略；个人通知统一进入每位用户确定性的「日程助手」私聊，助手不可用时以 SYSTEM 发送。所有生命周期通知均在 on_commit 后 best-effort 投递，提醒对瞬时错误保留重试状态。
- 触发点收敛到 ViewSet 用户操作路径(不用 signal，避免重复日程物化产生推送风暴):save/delete 前快照 → 值差分 → `transaction.on_commit`。重复日程 `one/following/all` 改期或取消每次操作只推一张带范围字段的卡，时间展示发起操作的场次。
- 防噪:改标题/描述/提醒不推;幂等 PATCH 和重复 RSVP 不推;时间+人同变只发一张 time_changed(携 added/removed_count);RSVP 状态真正变化时仅通知组织者;destroy 用删除前快照推 cancelled。
- 重复系列不可范围化修改参与人；双端隐藏入口，API 显式提交 `attendee_ids` 返回 400。

## 7. 已知限制(设计内)

- 重复规则、系列视频会议与范围化参与人编辑仍不在本期；重复场次来源继承、按场次提醒和范围化变更/取消卡已经闭环。
- 跨组织会话成员:忙闲列置灰「不可见」,不参与「都有空」判定,不预选为参会人。
- 共同工作时间按浏览器/设备本地时区 09:00-18:00,跨时区团队不在本期。
- 未升级客户端对 event-card 显示 JSON 原文(内部工具,双端同波发版收敛;必要时 M3 可降级发 system 纯文本)。

## 8. 交付记录(2026-07-20)

- 第 0 步(顺手修的现网 bug):`perform_update` 未定义 `room` NameError(PATCH 带 attendee_ids 必 500)+ 窗口过滤测试 URL 编码假阴 —— we-meet `a9ba0e78`。
- M1 Web 会话日历抽屉+日程卡片 —— we-meet `14368971`(tsc -b + eslint 通过;freeSlots 算法 esbuild+node 断言验证,前端无测试基建)。
- M2 Android 四视图+忙闲对比+IM 集成 —— we-meet-android `6fc0b23`(assembleDebug 通过,APK 已出)。
- M3 变更推送 —— we-meet `0e62e5a0` + we-meet-android `f2a40e3`(后端日历全范围 38 测试绿;core 全量套件中 rooms/recording 等 80 个失败为分叉既有,与 P8 无关,已用 HEAD 对照确认)。
- ⚠️ 最新版本上线必须应用迁移 **0091**：为存量物化子场次补来源，并静默标记已过触发点，避免升级后集中补发迟到提醒。

## 9. 部署步骤(阿里云,沿用「latest 标签 + 手动 rollout」模型)

> 通用背景与踩坑详解见 [../extensions/移动端扩展功能部署步骤.md](../extensions/移动端扩展功能部署步骤.md)。
> 拓扑:`aliyun-sjy`(K3s 主节点,meet 全栈)。本次 **Keycloak(aliyun-zlm)、
> duo-im-server 服务端、summary/agents 镜像、values 均零改动**,不用碰。

### 改动面

| 改动 | 动作 |
|------|------|
| backend(M3 代码 + 迁移 **0062** + 第 0 步 bugfix) | 重建 **backend 镜像** + rollout + **migrate** |
| frontend(M1 会话日历抽屉/日程卡片) | 重建 **frontend 镜像** + rollout |
| Android(M2/M3,we-meet-android `6fc0b23`+`f2a40e3`) | 走既有发包流程出新包 |
| values.meet.yaml / values.secrets.yaml | **无变更**(DUO_IM_CONFIGURATION 已有,无新 env) |

### 步骤 0 — 推送代码(本机)

两仓 commit 已就绪待手动 push:we-meet(`a9ba0e78`/`14368971`/`0e62e5a0`+docs)、
we-meet-android(`6fc0b23`/`f2a40e3`)。aliyun-sjy 的 `git pull` 依赖远端。

### 步骤 1 — 构建并推送镜像(PC,VPN 开着)

```bash
bash deploy/aliyun/build-and-push.sh backend frontend
```

> ⚠️ 代码改动必须经此步重推镜像;ECS 上 `git pull` 不会更新 registry。

### 步骤 2 — 滚动 + 迁移(aliyun-sjy)

```bash
ssh aliyun-sjy && cd <repo> && git pull

# values/chart 本次无变更,helm upgrade 会是 no-op,可跳;核心是强制滚动:
kubectl -n meet rollout restart deploy/meet-backend deploy/meet-frontend
kubectl -n meet rollout status  deploy/meet-backend  --timeout=5m
kubectl -n meet rollout status  deploy/meet-frontend --timeout=5m

# 迁移(★ 本次关键):从新 backend Pod 手动跑,别指望 helm migrate hook
kubectl -n meet exec deploy/meet-backend -- python manage.py migrate --no-input
kubectl -n meet exec deploy/meet-backend -- \
  python manage.py showmigrations core | tail -3   # 应见 0062_calendarevent_source_conversation_id [X]
```

### 步骤 3 — P8 冒烟(Web,meet.we-meet.online)

1. 私聊 → 头部日历按钮 →「查看日历」抽屉:两列忙闲与日历页色块一致;拖选时段 → 底部判定文案正确。
2. 从抽屉创建日程 → 日历页出现、参会人齐;**会话内出现日程卡片**,会话列表预览「[日程]」;点卡片可 RSVP/入会。
3. 到日历页改该日程时间 → 会话收到「已改期」变更卡(带新旧时间);删除 → 「已取消」卡。改标题 → **不应**有卡片。
4. 群聊「群成员日历」:多列横滚、跨组织成员置灰计数、建议时段 chips 可点。
5. 非会话来源的日程(日历页直接建)改时间 → 无任何推送。

### 步骤 4 — Android 发包

新 APK 已本地构建(`app-debug.apk`);正式内测走既有发包流程(tag → CI → 蒲公英)。
**旧安装包对 event-card 显示 JSON 原文** —— 属已知降级,发包后引导升级即可。

### 回滚

```bash
helm -n meet rollback meet     # 镜像/配置回上一 release
# 迁移回滚(如必要;0062 单列 additive,风险低):
kubectl -n meet exec deploy/meet-backend -- python manage.py migrate core 0061
# 注:回滚后新前端仍会发 source_conversation_id,DRF 对未知字段静默忽略,安全。
```
