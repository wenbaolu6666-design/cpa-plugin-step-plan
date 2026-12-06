# Step Plan OAuth for CLIProxyAPI

独立的 CPA 动态插件。支持 Windows、Linux 和 macOS 的 amd64 与 arm64。支持阶跃星辰国内 Step Plan 的浏览器授权、聊天模型发现、活动额度优先抵扣与高峰自动排队、订阅积分与开放平台余额/消费/有效期展示、科研专属额度（StepThesis）独立卡片与统计隔离，以及普通和流式 Chat Completions。

1. 从 [GitHub Releases](https://github.com/wenbaolu6666-design/cpa-plugin-step-plan/releases/latest) 下载与操作系统及 CPU 架构匹配的安装包并解压（或直接从插件商店安装）。
2. 在 eCPA 的「插件 → 本地安装」选择 `step-plan-oauth.dll`（Windows）、`step-plan-oauth.so`（Linux）或 `step-plan-oauth.dylib`（macOS），在本地插件中启用。按 eCPA 的提示加载插件。
3. 到「接入与路由 → OAuth」打开 Step Plan 登录项并完成阶跃账号授权。
4. （可选）若持有 StepThesis 科研助力计划专属 Key，在插件管理页打开 `step-plan-oauth` 的「配置」填入 `research_api_key` 保存，插件会自动生成一张独立的 `StepThesis` 科研凭据卡片，独立使用 `step-plan/step-5-research` 模型并在原版客户端中与官方订阅卡分开统计额度与用量。

插件 OAuth 标识为 `step-plan-oauth`，对外模型 ID 保留 `step-plan/` 前缀，例如 `step-plan/step-5`（优先消耗免费活动赠送积分，活动用完或到期后自动无感切换至月度订阅套餐）。聊天模型由账号的模型目录决定，语音端点未集成。需要具备动态插件支持的 CLIProxyAPI 8.1.11 或兼容版本。
