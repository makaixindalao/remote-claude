import { createContext, useContext } from 'react'

// 子代理的过程从哪取（../../subagents.go）：对话页是 /api/chats/<id>/agent?，会话记录页是 /api/session/agent?project=…&id=…&。
// 带好了问号和前面参数，后面接 tool=<派它的 tool_use id> 或 agent=<agentId>
export const SubagentSource = createContext<string | undefined>(undefined)

export const useSubagentSource = () => useContext(SubagentSource)
