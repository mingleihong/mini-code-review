# mini-code-review

用于审查 Git 变更的 Go CLI。运行时依赖 Git 和支持函数调用的 Chat Completions 端点。Go 代码只使用标准库。

```text
Git Diff → 上下文收集 → LLM Agent → Tool Calling → Bug 检查 → Review Filter → JSON 输出
```

## 运行

在本项目目录运行。需要 Go 1.24+，目标 Git 仓库至少有一个提交。

可以使用任意服务商或自建服务，只要它提供支持函数调用的 Chat Completions API。将 `LLM_BASE_URL` 设为服务商提供的 API 根地址，程序会在其路径后自动拼接 `/chat/completions`。将 `LLM_MODEL` 设为模型名。使用 Bearer 认证时设置 `LLM_API_KEY`，无需认证的端点可省略密钥。

```powershell
$env:LLM_BASE_URL = 'https://llm.example.com/v1'
$env:LLM_MODEL = '<model-with-function-calling>'
$env:LLM_API_KEY = '<your-key>'  # 仅在需要 Bearer 认证时设置
go run .
go run . --repo 'C:\path\to\repo' --base HEAD~1 --head HEAD
```

模型端点会收到 Git 补丁、工具读取的代码，以及过滤阶段的候选问题。

`--repo` 默认当前目录，`--base` 默认 `HEAD`。省略 `--head` 时比较基准提交与当前工作区，包含已暂存和未暂存的已跟踪变更。指定 `--head` 时直接比较两个提交，工具也从目标提交读取文件。未跟踪文件不进入工作区审查。

## 审查流程

1. 收集统一 diff，计算可评论的文件和目标行。新增行可作为锚点，仅删除的 hunk 可以用附近留存的行定位。整文件删除、二进制和纯元数据变更没有可评论的目标行。
2. Agent 用 `file_find` 按路径查找文件，用 `file_read` 读取目标版本的行范围。工具只读取 Git 识别的普通文件。
3. Agent 通过 `code_comment` 提交具体 bug 的触发条件和影响，通过 `task_done` 结束审查。程序校验路径、行号和字段，并去除重复提交。
4. 独立的 Review Filter 只删除被补丁直接证伪的候选问题。过滤请求失败或返回无效结果时保留候选问题，并在 JSON 中记录警告。

成功时 stdout 只输出一个 JSON 对象。`reviewed_files` 表示有可评论目标行的文件。没有候选问题时跳过过滤调用，没有可评论文件时跳过模型调用。Agent 请求失败、未在 12 轮内完成或 diff 超过 96 KiB 时，命令以非零状态退出并将错误写到 stderr。

```json
{
  "reviewed_files": ["checkout.go"],
  "findings": [
    {
      "path": "checkout.go",
      "line": 21,
      "severity": "medium",
      "title": "Empty carts cause a panic",
      "description": "When the cart is empty, items[0] panics before the handler can return an empty total. Check the length first."
    }
  ],
  "filtered_count": 0
}
```

```powershell
go test ./...
```
