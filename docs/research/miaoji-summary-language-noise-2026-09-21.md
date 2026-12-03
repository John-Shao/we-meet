# 噪声纪要基线与源语言约束（2026-09-21）

独立质量专项，不占用共享批次号。专项未整体关闭；本轮完成 Helm 393 定向复核、三组噪声配对基线和已知源语言的生成约束。保留首次失败，不用重复调用的最好结果替代基线。

## Helm 393 生产复核

用户回执：backend `f7fbcea77`，agents `2651b6afa`，frontend `696a7768f`。在既有隔离测试记录上分别显式生成一次中文和英文纪要；输入与前次校对版本一致，没有重新转写或修改原文。[完整生产证据](evaluations/miaoji-summary-quality-production-393.json)含输入、旧版本、新输出及快照。

| 项目 | 结果与边界 |
|---|---|
| 未知责任人 | 英文 review transcript 的 owner_text 为空；Alice/Bob/陈晨仍保留。占位处理已取得生产证据。 |
| 金额与截止时间 | 保留 15,000 not 50,000，没有编造旧批准金额；Bob 保留 before Thursday afternoon。 |
| 无依据扩写 | 中文待办出现“负责术语校对并完成提交”，原文未明确“提交”；记为失败。 |
| 条件与事件 | 中文概述仍写“指出临时文件清理失败的问题”，章节写“处理……问题”；存在把原则写成实际事件的风险，未关闭。 |
| 保留录音 | 正文保留复核前不删除，但 due_text 写 before the review；保留条件不等于完成截止时间，该字段需继续改进。 |
| 引用与历史 | 所有新引用的 segment/revision/时间与冻结快照精确相符；旧版本 content 逐份比对不变。新任务均 partial，coverage unverified；不是事实质量通过。 |

中文 job `dbe7ed5d-2b94-4b93-ab77-67a3b46b862f`；英文 job `ad081acc-d21b-445e-89ba-13ee3981be82`。

另外，只读复查 Helm 392 两项任务，状态及 diagnostics 与发布前完全相同：[跨发布历史证据](evaluations/miaoji-asr-history-after-release-393.json)。静音仍为 incomplete/no_speech_detected、0 finals，保留 transcription_poll/no_speech/6458ms；正常中文仍 succeeded/4 finals。确认 backend 自然发布后可查询，没有人为重启 agents、等待 30 天或破坏生产存储。其他阶段、取消和过期清理仍以本地故障注入测试为证据。

## 冻结噪声配对基线

[输入及标准](evaluations/miaoji-summary-noise-language-inputs.json)绑定既有音频和首次 ASR 结果的 SHA256；[8 次首次模型结果](evaluations/miaoji-summary-noise-language-results.json)包含原始输出、解析结果、提示哈希和耗时。模型 qwen3.8-flash，关闭自动重试。没有新 ASR 请求、生产记录修改或通知。

三组音频为英文双声线白噪声 SNR 10dB/0dB，以及中文术语白噪声 10dB。每组使用首次 ASR 文本与冻结脚本校对文本各生成一次，再加两个原有中文条件控制样本。ASR 文本未补语言标签；脚本参考文本按已知语言标注 en/zh，因而配对差异包含文本和元数据，不能当成单一变量的随机试验。所有样本身份为空，不伪造 A/B 实名或 DER。

| 首次结果 | 逐项评审（Codex，未经人工复核） |
|---|---|
| 英文 noise10 ASR | Friday、Alice/Bob、15,000 not 50,000、before Thursday afternoon 保留；“我”仍无实名。录音保留条件被填进 due_text，不合适。 |
| 英文 noise10 参考 | 同样保留上述要点；概述添加 correcting a potential misunderstanding，原文没有明确发生误解。概述 until after the review 超出“不在复核前删除”的严格时间边界；due_text 同上。 |
| 英文 noise0 ASR | 关键金额/否定、明确责任人、截止时间保留；review 未猜测姓名。引用有效不等于完整语义都通过。 |
| 英文 noise0 参考 | 关键要点保留；概述 until after the review 同样强化了保留时间边界。 |
| 中文术语 noise10 ASR | 沿用 ASR 错词“妙计”；陈晨、周五下午三点前保留。概述“指出……失败的问题”仍有事件化风险。 |
| 中文术语 noise10 参考 | 保留“妙记”、陈晨、期限；正文以“失败时”表达原则。概述“针对……情况”仍应由人工复核歧义，不以关键词命中判定全面通过。 |
| conditional-only | 本次保持中文，保留当前成功/未失败、重传未决定；action_items 为空。上一轮同输入输出英文仍保存在旧证据中。 |
| actual-failure | 本次中文；一次实际失败、陈晨、明天上午十点前保留；通知李敏仍带再次失败条件。条件通知进入 action_items，但 owner/due 为空，不能据此自动创建无条件业务待办。 |

8/8 通过实际解析器的引用和结构校验，不是 8/8 语义通过。此前两组干净语音的配对结果见[事实质量](miaoji-summary-fact-quality-2026-09-21.md)及[语义复核](miaoji-summary-semantics-2026-09-21.md)。静音没有原文，不请求纪要。至此已有五组非静音合成音频的 ASR/参考文本纪要基线；它们不覆盖真人多人、真实背景噪声或交叠。

## 本轮实现与验证

当所有非空原文段落均具有同一种已知源语言元数据时，明确要求该语言生成；未知、混合或不支持的标签继续使用原有“主要源语言”规则。标签只映射到固定白名单，不将任意元数据拼入系统指令，不根据界面语言猜测。保留专名、引用和原文；不会纠正或翻译 ASR 文本。

直接生成和最终汇总使用冻结原文快照；长文提取使用各块自己的语言，汇总不会因模型中间结果变成英文而跟随英文。分块提示版本由 2 升至 3，避免复用不同语言约束下的缓存。版本 1/2 的旧长文计划在付费调用前拒绝，保留已有纪要，需要显式重新生成；无自动重试。

69 项相关回归通过；补充直接生成、英文中间结果的中文汇总及版本 2 缓存拒绝后，共 72 个独立相关用例通过（重复运行不累加）。Ruff 检查和格式化通过。新增测试使用真实数据库状态、模拟模型传输；上述 8 份候选是实际供应商调用，两者不混称生产验收。

下一步仅部署 backend，无数据库迁移。先让在途长文纪要完成，再发布固定镜像；发布后对明确中文元数据的隔离记录复核。ASR 原语言/术语候选、条件事件化、待办扩写和保留期限语义仍需继续改进；真人标注样本及 App 画面仍有外部阻塞。

## 固定版本交付

实现与证据提交 `eb9f94dca` 已推送。由该提交的 Git archive 构建 backend-production，未包含其他窗口的未提交改动；镜像已推送：

- `duo-agent-cn-guangzhou.cr.volces.com/we-meet/meet-backend:eb9f94dca`
- Registry digest：`sha256:52be242f22fc56da69bf9547f6964101183303ecbb3bf74d2dfc770361ff49b1`

让在途长文纪要完成后，在生产主机执行：

```bash
bash deploy/aliyun/release-meet.sh --tag eb9f94dca backend
```

本轮停在生产部署依赖；收到回执后继续源语言定向生产复核及剩余质量事项。不把候选模型结果当作已上线结果。

## Helm 394 后续

用户已部署 backend 7fffb1f9f，与本页实现运行代码一致。现有隔离样本源语言字段为空，因此生产只验收空语言回退，未将其冒充已知语言分支通过；[边界及 ASR 候选](miaoji-asr-language-candidates-2026-09-21.md)已记录。
