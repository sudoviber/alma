# 提供商设置

配置 AI 提供商和管理 API 密钥。

## 什么是提供商？

提供商是为 Alma 聊天功能提供支持的 AI 服务。你可以配置多个提供商并在它们的模型之间切换。

## 支持的提供商

### 内置提供商

| 提供商 | 描述 |
|--------|------|
| **OpenAI** | GPT-4、GPT-4o、GPT-3.5 模型 |
| **Anthropic** | Claude 3.5、Claude 3 模型 |
| **Google Gemini** | Gemini 1.5、Gemini 2.0 模型 |
| **DeepSeek** | DeepSeek Chat 和 Reasoning 模型 |
| **AiHubMix** | 多提供商聚合服务 |
| **GitHub Copilot** | 使用你的 Copilot 订阅 |
| **Claude 订阅** | 使用你的 Claude.ai 订阅 |

### 自定义提供商

添加任何 OpenAI 兼容的 API 端点作为自定义提供商。

## 添加提供商

### 内置提供商

1. 点击 **添加提供商** 按钮
2. 从列表中选择一个提供商
3. 输入你的 API 密钥
4. 点击 **保存**

### 自定义提供商

1. 点击 **添加提供商** → **自定义**
2. 输入：
   - **名称**：提供商的显示名称
   - **Base URL**：API 端点（如 `https://api.example.com/v1`）
   - **API Key**：你的认证密钥
3. 点击 **保存**

## 管理提供商

### 启用/禁用

切换任何提供商的开关以启用或禁用它。禁用的提供商不会出现在模型选择器中。

### 编辑

1. 点击提供商上的 **设置** 图标
2. 修改配置
3. 点击 **保存**

### 删除

1. 点击 **删除** 图标
2. 确认删除

## 模型管理

### 查看模型

点击提供商以展开并查看可用模型。

### 刷新模型

点击 **刷新** 按钮从提供商获取最新的模型列表。

### 模型能力

模型显示能力徽章：
- **Vision**：可以处理图片
- **Tools**：支持函数调用
- **Reasoning**：扩展思考能力
- **Context**：Token 上下文窗口大小

### 启用/禁用模型

切换单个模型以控制哪些出现在模型选择器中。

## 分享 Claude Code

可以把一台电脑上的 Claude Code 借给另一台电脑上的 Alma 使用，两台电脑需要在同一网络或通过 Tailscale 连接。Claude Code 用分享方的登录，在分享方的电脑上运行；文件、命令、Skill 和 MCP 服务器都留在你正在使用的电脑上，改动文件、运行命令或调用 MCP 工具之前，Alma 会在这里征求你的同意。如果分享方是 Windows 或 Linux，需要在它的防火墙里放行 Alma。

1. 在装有 Claude Code 的电脑上打开它的提供商页面，开启 **分享这个 Claude Code**，然后邀请对方。你会得到一个链接，24 小时内有效，只能用一次。
2. 在另一台电脑上点击 **+** → **使用别人分享的提供商**，粘贴链接。

你可以随时暂停或移除某个人。对方的用量计入你的 Claude 额度，对话内容会经过你的电脑。请先确认你的 Claude 套餐允许分享。

## 提供商特定设置

### OpenAI
- 标准 API 密钥认证
- 支持所有 GPT 模型

### Anthropic
- 来自 console.anthropic.com 的 API 密钥
- 支持 Claude 模型

### Google Gemini
- 来自 Google AI Studio 的 API 密钥
- 支持 Gemini 模型

### GitHub Copilot
- 使用你现有的 Copilot 订阅
- 需要 GitHub 认证
- 不需要单独的 API 密钥

### Claude 订阅
- 使用你的 Claude.ai 订阅
- 基于会话的认证
- 不需要单独的 API 密钥

### 自定义提供商
- **Base URL**：完整 URL，如需要包含 `/v1`
- **使用 Max Completion Tokens**：为需要 `max_completion_tokens` 而非 `max_tokens` 的提供商启用

## 提示

- 保护好 API 密钥 - 永远不要分享
- 禁用未使用的提供商以简化模型选择器
- 在提供商 API 更新后使用刷新按钮
- 使用通用设置中的工具模型测试功能测试提供商
