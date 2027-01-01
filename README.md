# Step OAuth for CLIProxyAPI

独立的 CPA 动态插件。支持 Windows、Linux 和 macOS 的 amd64 与 arm64。支持阶跃星辰国内 Step Plan 的浏览器授权、聊天模型发现（含上游开放后的 `deepseek-v4.1-flash`）、活动额度优先抵扣与高峰自动排队、订阅积分与开放平台余额/消费/有效期展示、可选的科研专属额度（StepThesis）独立卡片与统计隔离，以及普通和流式 Chat Completions / Responses。

1. 从 [GitHub Releases](https://github.com/wenbaolu6666-design/cpa-plugin-step-plan/releases/latest) 下载与操作系统及 CPU 架构匹配的安装包并解压（或直接从插件商店安装）。
2. 在 eCPA 的「插件 → 本地安装」选择 `step-oauth.dll`（Windows）、`step-oauth.so`（Linux）或 `step-oauth.dylib`（macOS），在本地插件中启用。按 eCPA 的提示加载插件。
3. 到「接入与路由 → OAuth」打开 Step 登录项并完成阶跃账号授权。
4. （可选）若持有 StepThesis 科研助力计划专属 Key 且需要显示科研额度卡片，在插件管理页打开 `step-oauth` 的「配置」，将 `research_enabled` 设为开启并填写 `research_api_key` 保存，插件会自动生成或启用一张独立的 `StepThesis` 科研凭据卡片，使用 `step-plan/step-5-research` 模型并与官方订阅卡分开统计额度与用量；不填或保持关闭时默认不显示、不启用。

插件安装 ID 为 `step-oauth`（OAuth 标识兼容 `step-plan-oauth`），对外模型 ID 保留 `step-plan/` 前缀，例如 `step-plan/step-5`（优先消耗免费活动赠送积分，活动用完或到期后自动无感切换至月度订阅套餐）；当账号上游开放 `deepseek-v4.1-flash` 后，会自动暴露 `step-plan/deepseek-v4.1-flash`（同样优先消耗活动额度，活动耗尽或过期后才使用月度订阅；订阅通道的月度上限按官方套餐规则为月度 Credit 的 10%）。聊天模型由账号的模型目录决定，语音端点未集成。需要具备动态插件支持的 CLIProxyAPI 8.1.11 或兼容版本。
