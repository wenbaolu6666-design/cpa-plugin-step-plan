# 更新日志

## v0.1.1（2026-12-02）

- 安装包补齐 Windows、Linux 和 macOS 的 amd64 与 arm64，共六个平台包。
- 各平台统一使用商店可识别的 ZIP 目录结构，发布页提供覆盖六份 ZIP 的 SHA-256 校验和。需要在 Windows arm64、Linux 或 macOS 安装的用户可升级到此版。

## v0.1.0（2026-12-02）

- Step Plan OAuth 首个商店兼容版本。支持国内 Step Plan 浏览器授权、按账号发现聊天模型、查询订阅与附加积分，以及普通和流式模型调用。
- 模型保留 `step-plan/` 前缀。此版提供 Windows amd64 插件包和 SHA-256 校验和，适用于需要从 CPA 系列商店安装的用户。

## v0.1.0-test.20261202.1

- 初版 Step Plan OAuth 插件。授权后可查询账号的聊天模型和套餐积分，支持普通和流式响应。
- 对外模型 ID 保留 `step-plan/` 前缀。此版本用于 Windows amd64 安装和兼容性验证。
