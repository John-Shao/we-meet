# Work 当前状态

> 本文由 `scripts/work-status.mjs` 生成，勿手改。生产事实记录在 [status.inputs.json](status.inputs.json)（每项带证据引用）；动态门禁与仓库迁移 tip 由脚本现算。人工改状态请改 inputs 后重跑脚本。最近核实：**2026-12-02**（生成日期另见 status.json 的 `generated_at`，两者不同义）。

## 阶段

| 项 | 值 |
|---|---|
| 产品阶段 | r0a |
| 当前闸门 | r0a-pilot-readiness |
| r0a | deployed-pilot-environment |
| r0b | pilot-runtime-rolled-out-real-provider-unverified |

## 试点门禁（动态，现算）

`go=false`，blockers：C17:slo_not_measured。

| start | pilot | scale | measurement | SLO | residual | unstatedReopen |
|---|---|---|---|---|---|---|
| 0 | 0 | 0 | 1 | 0/12 | 32 | 7 |

现取命令（仓库根）：

```bash
node --input-type=module -e "const p='./docs/plan/assets/work-r0a-ops-2026-10-25/',fs=await import('node:fs'),o=await import(p+'ops-model.mjs'),c=JSON.parse(fs.readFileSync(p+'pilot-checklist.json','utf8')),s=JSON.parse(fs.readFileSync(p+'slo-pilot.json','utf8')),g=o.goNoGo(c,s);console.log('go='+g.go,'blocker='+g.blockerCount,'start='+g.startBlockerCount,'pilot='+g.pilotBlockerCount,'scale='+g.scaleBlockerCount,'measurement='+g.measurementBlockerCount,'slo='+g.sloMeasuredCount+'/'+g.sloMetricCount,'residual='+g.residualCount,'unstatedReopen='+g.unstatedReopenCount)"
```

读法：三档桶（start/pilot/scale）与测量面分开看；红可能只来自测量面（SLO 未实测）。**闸门绿≠已试点**，也≠残口为零。

## 生产前置条件

- runtime-sandbox-isolation
- real-provider-e2e
- real-content-store-validation
- governance-consumer-production-validation

rollout 范围：已裁 rollout 包＝增量 0040–0062（整包一次，39→62；2026-11-22 主签重切，取代 2026-11-14 的 0040–0045／39→45，取代关系照原文留档）。2026-11-24 已由主签逐步授权并执行：第一步 --migrations-only、第二步 --enable-advance 均 rc=0，台账 62，worker／api／authz 等 15 个二进制与 V／W／Y 安装面已落，Node runtime 未换；W 新脚本已于 12:46:05 实际成功备份。c73adea2a 重建包已上传到 /root/work-release-0062-c73adea2a，75 条 SHA256SUMS 全 OK，ledger／package preflight 与官方 verifier 均 rc=0；15 个运行时二进制与旧包逐字节相同。真实供应商 E2E、J39、C13 仍未闭合；治理消费者仓库安装、专用角色/mTLS、证书预检与健康告警链已闭合；2026-11-27 只读复核确认专用 DB 角色已存在且属性正确，但生产 unit/env、有效客户端证书、组织清单与告警投递仍未部署或取证；目录组织为 4a2d3f28-38b9-4d6c-8614-70ef9a83960d 与 first-org，现有 reconcile/retention/gauge 清单均缺 first-org，cancel/governance env 尚不存在；2026-11-29 仓库已移除三份扫描模板的硬编码 demo org，并令全量 rollout 在首次写入前 exact-check 三份主机清单，但生产配置仍未修改；63–83 静态审计无迁移期删表/重写，0063 热表锁风险已由现场 121／0 行、无长事务、229GiB 可用空间佐证，隔离 PostgreSQL 的 tip62→83、失败回滚与中断恢复定向测试通过；0084 仅新增恢复 offer 函数，无表/列/索引变更，真库身份/撤销/checkpoint 边界、heartbeat→signed offer→ready/start 与 tip62→84 catalog 兼容回归通过；0073 起六参 cursor API 故意拒绝，migrations-only 后至新 API 替换前该恢复端点不可用；catalog 回归确认 0062 的关系/列/约束、238 个函数签名与函数权限全部保留、新增 20 个函数/重载；生产 clone/catalog drift 与正式 rollout 仍待授权；0085 ExecutionProfile registry／verified device binding／probe gate、0086 configuration-probe 提交链、0087 签名 offer probe 元数据、0088 内部 grant／Broker/Node 固定模板执行、model_result ack→model_probe receipt 桥接与 0089 expiry-only preview refresh、0090 设备 owner probe 状态读面、0091 签名 offer canonical 资源上界、0092 数据库有限上界、Node bundle output/request-byte 运行时校验与 0093 owner-only 原子激活、0094 model binding 目标策略加固、0095 ExecutionProfile owner 撤销、0096 ExecutionProfile 生命周期列表、0097 active ExecutionProfile 读取与桌面本机执行面板仅落在仓库，尚未部署；0098 恢复 checkpoint 推进语义、Broker 跨会话 checkpoint 恢复与 pending action supersede 仅落在仓库，尚未部署；clean `work-release-0098-8bb404754` 已从提交 `8bb404754217c4060bb57b1771ab95969fad0fd5` 构建，`RELEASE_DIRTY=0`、`MIGRATION_TAIL=98`、17 binaries、83 SHA256SUMS 全 OK、官方只读 package-shape preflight PASS；2026-11-29 provider 指标批次已提交并推送 `4cd316f3530078c4cec273ff26d32408369bddcb`，clean `work-release-4cd316f35` 为 `RELEASE_DIRTY=0`、`MIGRATION_TAIL=98`、18 binaries、88 SHA256SUMS（86 可见＋2 隐藏清单）全 OK、官方只读 package-shape preflight PASS；归档 109157207 bytes、sha256=`3f4cdbdfc7d852676881e4a1cbc4f2297d13cf447c19a7b4adc91d72d6bfef3b`，解包后 88 条校验全 OK。`work_provider_requests_total` 与可选 loopback egress metrics endpoint 已落在仓库，未改生产 env/unit/scrape；`work_model_ttft_seconds` 已由 OpenAI 兼容 SSE 的首个公开 `delta.content` 采样，JSON 回退不采样，但生产 egress scrape 未配置，30 天窗、真实 paging 与 12 项 SLO 结论不变；桌面 WorkDriver 已严格读取 active device_local ExecutionProfile 的 canonical 上界与 listener policy，Broker 已签发 model_binding native proof、桌面已复算完整 binding hash 并提交建绑定；本机执行面板已接通当前会话、绑定、probe 提交、配置面待审批模型请求与 probe 轮询；Broker 已签发固定空 grant 的 configuration-probe local_intent，真实 Windows Broker→Gateway→REST→PostgreSQL 已完成模型审批、model_result ack、signed model_probe receipt 与 binding verified 全链；真实供应商验收仍未闭合；真实 Broker→API 的 binding、artifact、取消、租约失效、重启重发、跨会话 finish 与显式改绑 checkpoint 恢复已通过；1 条 failed Run 的 held reservation 未释放，W 的重建可移植性仍受仓外三件限制。2026-11-30 代码走查修复批已提交并推送至 `8443d2bea6a0f249ca3b30f3b8a5a51e8825e100`：覆盖设备取消重放、响应上限、Windows env、Broker shutdown、Supervisor fence/replay、gateway body timeout、SSE choice/index、provider transport、0099 task 删除 content_reference、0100 rejection crash recovery、artifact/checkpoint 原子事务、Temporal 私钥/Secret 移除、PKI fail-closed、registry argv、rollout env 恢复、Content backup flock、Trivy 阻断与 privileged Action SHA 固定。clean `work-release-8443d2bea` 为 `RELEASE_DIRTY=0`、`MIGRATION_TAIL=100`、18 binaries、88 SHA256SUMS 全 OK；归档 110730646 bytes、sha256=`51e050a32a931f0e05c9e8eb01523fb0511773dcfacb2befeda1325f54006d3a`，解包后 88/88 校验通过。最终 Work R0a gates、Release guard、meet Workflow 全部 success；未部署、未改生产 env/unit/scrape。Temporal 实际证书轮换仍需生产授权。

## 真实客户数据准入

**允许：否**。阻断：

- external-security-audit-J39
- cloud-kms-reopen-condition

接任何真实客户数据前必须完成外部安全审计（J39）；当前仅演示组织＋演示数据。

## 迁移与部署

| 项 | 值 |
|---|---|
| 仓库迁移 tip | 103 |
| 现网迁移 tip | 62 |
| 现网发布包 | work-release-0062-c73adea2a |

Runtime 已验证：否。0062 runtime 已替换并完成 healthz／Host orgs 200、reconcile 空扫描与官方 verifier rc=0，但生产 Runtime 仍无容器隔离（裸 spawn）。2026-11-30 DeepSeek 非生产 real E2E 已成功：HTTP 200、Run/Operation succeeded、receipt/usage/artifact/version 各 1；该证据不替代生产 Runtime 隔离或生产准入验收，生产前置条件仍未关闭。

Content Store：nonprod-real-oss-verified-prod-local-pilot-zero-real-requests。云 KMS：not-connected-scope-exception-D03B。外部安全审计已执行：否。

## 人工事实的证据引用

每项事实的核实日期与证据路径（脚本校验路径存在；完整 reason 见 status.json 的 `fact_evidence`）。

| 事实 | 核实日期 | 证据 |
|---|---|---|
| runtime_verified | 2026-11-30 | `docs/plan/assets/work-r0a-runtime-2026-10-25/policy/sandbox-profile.json`、`src/work/node/src/supervisor.mjs`、`src/work/node/test/supervisor-provider.test.mjs`、`docs/plan/assets/harness-lab/h02-supervisor.test.mjs`、`docs/plan/assets/work-r0a-design-2026-10-25/provider-real-2026-11-30/evidence.json`、`docs/plan/assets/work-r0a-design-2026-10-25/provider-real-2026-11-30/provenance.json`、`docs/work/security.md`、`docs/work/operations.md` |
| external_security_audit_done | 2026-11-16 | `docs/work/security.md`、`docs/work/decisions/0023-static-single-layer-encryption.md` |
| content_store | 2026-12-02 | `src/work/internal/content/local.go`、`src/work/internal/content/oss.go`、`src/work/internal/content/oss_integration_test.go`、`docs/plan/assets/work-r0a-design-2026-10-25/content-store-real-oss-2026-12-02/evidence.json`、`docs/plan/assets/work-r0a-design-2026-10-25/content-store-real-oss-2026-12-02/provenance.json`、`src/work/internal/content/lifecycle.go`、`src/work/internal/content/rekey.go`、`src/work/internal/content/snapshot_lock_unix.go`、`src/work/internal/content/snapshot_lock_windows.go`、`src/work/deploy/ecs/work-content-backup.py`、`src/work/scripts/retention-scan.sql`、`src/work/scripts/run-retention-scan.sh`、`docs/work/security.md`、`docs/work/operations.md` |
| cloud_kms | 2026-11-16 | `docs/work/decisions/0023-static-single-layer-encryption.md`、`docs/work/security.md` |
| migration | 2026-12-02 | `docs/work/operations.md`、`src/work/deploy/ecs/verify-r0a-0027.sh` |

## 入口

- 架构：[architecture.md](architecture.md) ｜ 安全：[security.md](security.md) ｜ 运维：[operations.md](operations.md)
- 决策：[decisions/](decisions/README.md) ｜ 项目索引：[work-project.md](work-project.md)
