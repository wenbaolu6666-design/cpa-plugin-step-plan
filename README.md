# Step Plan OAuth for CLIProxyAPI

独立的 CPA 动态插件。支持 Windows、Linux 和 macOS 的 amd64 与 arm64。支持阶跃星辰国内 Step Plan 的浏览器授权、聊天模型发现、活动额度与订阅积分查询、开放平台余额/消费与套餐有效期展示，以及普通和流式 Chat Completions。

1. 从 [GitHub Releases](https://github.com/wenbaolu6666-design/cpa-plugin-step-plan/releases/latest) 下载与操作系统及 CPU 架构匹配的安装包并解压。
2. 在 eCPA 的「插件 → 本地安装」选择 `step-plan-oauth.dll`（Windows）、`step-plan-oauth.so`（Linux）或 `step-plan-oauth.dylib`（macOS），在本地插件中启用。按 eCPA 的提示加载插件。
3. 到「接入与路由 → OAuth」打开 Step Plan 登录项并完成阶跃账号授权。

插件 OAuth 标识为 `step-plan-oauth`，对外模型 ID 保留 `step-plan/` 前缀，例如 `step-plan/step-5`。聊天模型由账号的 Step Plan 模型目录决定。语音端点未集成。若当前已启用同名模型的原生测试渠道，先停用那条 Step Plan 凭据，再验证插件的用量归因。

插件向 `https://api.stepfun.com/step_plan/v1/chat/completions` 转发请求，通过阶跃订阅用量接口查询套餐及积分。凭据由 CPA 管理。需要具备动态插件支持的 CLIProxyAPI 8.1.11 或兼容版本。
