import type { WorkflowNode } from './workflow-view'
import { controlGraph, type ControlNode, type ControlRoute } from './jev-control-flow'

// 控制流「流程图」紧凑节点的一行摘要。只读取已记录的原生参数与结果，
// 不改变任何记录；任何解析失败都回退到工具名，绝不抛错。
type Translate = (key: string, options?: Record<string, unknown>) => string
type JSONRecord = Record<string, unknown>

function isRecord(value: unknown): value is JSONRecord {
  return !!value && typeof value === 'object' && !Array.isArray(value)
}

function parseJSON(value: string | undefined): unknown {
  if (!value) return undefined
  try { return JSON.parse(value) } catch { return undefined }
}

function firstString(value: unknown): string {
  if (typeof value === 'string') return value.trim()
  if (Array.isArray(value)) {
    for (const item of value) { const text = firstString(item); if (text) return text }
    return ''
  }
  if (isRecord(value)) {
    for (const item of Object.values(value)) { const text = firstString(item); if (text) return text }
  }
  return ''
}

function truncate(value: string, limit = 80): string {
  const text = value.replace(/\s+/g, ' ').trim()
  return text.length > limit ? text.slice(0, limit) : text
}

function firstLine(value: string | undefined): string {
  if (!value) return ''
  return value.split(/\r?\n/).find(line => line.trim())?.trim() || ''
}

function outputText(output: unknown): string {
  if (!Array.isArray(output)) return ''
  return output.flatMap((part) => {
    if (!isRecord(part) || !isRecord(part.value)) return []
    const value = part.value
    if (value.case === 'text' || value.case === 'reasoning') {
      const inner = value.value
      return isRecord(inner) && typeof inner.text === 'string' ? [inner.text] : []
    }
    return []
  }).join('\n')
}

function toolName(node: WorkflowNode): string {
  if (node.item?.kind === 'tool_call') return node.item.toolCall.toolName
  const payload = node.record?.value.payload
  if (payload?.case === 'dispatch') return payload.value.call?.name || node.label
  if (payload?.case === 'result') return payload.value.result?.name || node.label
  return node.label
}

function toolArgsText(node: WorkflowNode): string {
  if (node.item?.kind === 'tool_call' && node.item.toolCall.toolArgs) return node.item.toolCall.toolArgs
  const payloads = [node.record?.value.payload, ...(node.related || []).map(record => record.value.payload)]
  for (const payload of payloads) {
    if (payload?.case === 'dispatch') {
      const data = payload.value.call?.arguments?.data
      if (data) return new TextDecoder().decode(data)
    }
  }
  const stepCall = node.step?.call
  if (stepCall?.arguments?.data) return new TextDecoder().decode(stepCall.arguments.data)
  return ''
}

function toolArgs(node: WorkflowNode): unknown {
  return parseJSON(toolArgsText(node))
}

function toolResultText(node: WorkflowNode): string {
  if (node.item?.kind === 'tool_call') {
    const native = node.item.toolCall
    const fromParts = outputText(native.toolResult?.output)
    if (fromParts) return fromParts
    if (native.result) return native.result
  }
  const payloads = [node.record?.value.payload, ...(node.related || []).map(record => record.value.payload)]
  for (const payload of payloads) {
    if (payload?.case !== 'result') continue
    const fromParts = outputText(payload.value.result?.output)
    if (fromParts) return fromParts
  }
  const fromStep = outputText(node.step?.result?.output)
  return fromStep
}

function httpSummary(node: WorkflowNode, t: Translate): string {
  const args = isRecord(toolArgs(node)) ? toolArgs(node) as JSONRecord : {}
  const method = typeof args.method === 'string' ? args.method.toUpperCase() : ''
  const rawURL = typeof args.url === 'string' ? args.url : ''
  let path = rawURL
  try { const url = new URL(rawURL); path = `${url.pathname}${url.search}` } catch { /* keep raw */ }
  const text = toolResultText(node)
  const result = isRecord(parseJSON(text)) ? parseJSON(text) as JSONRecord : undefined
  let status = ''
  if (result) {
    if (typeof result.http_status === 'number') status = String(result.http_status)
    else if (result.sent === false || ['denied', 'review_required', 'review'].includes(String(result.status))) status = t('webapi.flowNotSent')
    else if (['unknown', 'capture_failed'].includes(String(result.status))) status = t('webapi.flowUnknown')
  }
  if (!status) {
    const matched = text.match(/"http_status"\s*:\s*(\d{3})/)
    if (matched) status = matched[1]
    else if (/"sent"\s*:\s*false/.test(text)) status = t('webapi.flowNotSent')
    else status = node.state === 'failed' || node.state === 'interrupted' ? t('webapi.flowUnknown') : t('webapi.flowNotSent')
  }
  const command = [method, path].filter(Boolean).join(' ')
  return `${command || toolName(node)} → ${status}`
}

function bashSummary(node: WorkflowNode): string {
  const args = isRecord(toolArgs(node)) ? toolArgs(node) as JSONRecord : {}
  const command = typeof args.command === 'string' ? args.command : typeof args.cmd === 'string' ? args.cmd : firstString(args)
  const line = truncate(firstLine(command) || toolName(node))
  const exit = toolResultText(node).match(/\[exit code:\s*(-?\d+)\]/)
  return exit ? `${line} → exit ${exit[1]}` : line
}

function boardSummary(name: string, args: JSONRecord, t: Translate): string {
  if (name === 'webapi_board_oracle') {
    const action = typeof args.action === 'string' ? args.action : ''
    const number = typeof args.number === 'string' ? args.number : ''
    const items = Array.isArray(args.items) ? args.items.length : 0
    if (action === 'propose') return t('webapi.flowOraclePropose', { count: items })
    if (action === 'claim') return t('webapi.flowOracleClaim', { number })
    if (action === 'close') {
      const status = args.status === 'holds' ? t('webapi.flowOracleHolds') : args.status === 'refuted' ? t('webapi.flowOracleRefuted') : args.status === 'blocked' ? t('webapi.flowOracleBlocked') : typeof args.status === 'string' ? args.status : ''
      return t('webapi.flowOracleClose', { number, status })
    }
    if (action === 'drop') return t('webapi.flowOracleDrop', { number })
  }
  if (name === 'webapi_board_map') {
    const count = Array.isArray(args.endpoints) ? args.endpoints.length : 0
    return t('webapi.flowBoardMap', { count })
  }
  if (name === 'webapi_board_fact') {
    const add = Array.isArray(args.add) ? args.add.length : 0
    const retract = Array.isArray(args.retract) ? args.retract.length : 0
    return retract && !add ? t('webapi.flowBoardRetract', { count: retract }) : t('webapi.flowBoardAdd', { count: add })
  }
  if (name === 'webapi_board_read') {
    return t('webapi.flowBoardRead', { section: typeof args.section === 'string' ? args.section : '' })
  }
  return ''
}

/** 工具节点是否已有结果（原生 toolResult 或 JEV result 记录）。 */
export function workflowHasResult(node: WorkflowNode): boolean {
  if (node.item?.kind === 'tool_call' && (node.item.toolCall.toolResult || node.item.toolCall.result)) return true
  if (node.related?.some(record => record.value.payload.case === 'result')) return true
  if (node.step?.result) return true
  return !!node.events?.some(event => event.payload.case === 'toolResult')
}

/** 紧凑节点摘要；stage 仅用于模型/结果节点判断，工具摘要始终合并双方记录。 */
export function workflowCompactSummary(node: WorkflowNode, t: Translate): string {
  try {
    if (node.kind === 'agent') {
      const args = isRecord(toolArgs(node)) ? toolArgs(node) as JSONRecord : {}
      const prompt = node.item?.kind === 'subagent_run' ? node.item.prompt || '' : typeof args.prompt === 'string' ? args.prompt : ''
      const oracle = prompt.match(/O-\d+/)?.[0] || (typeof args.name === 'string' ? args.name : node.label)
      return t('webapi.flowSubagent', { name: oracle })
    }
    if (node.kind === 'tool') {
      const name = toolName(node)
      switch (name) {
        case 'subagent': {
          const args = isRecord(toolArgs(node)) ? toolArgs(node) as JSONRecord : {}
          const prompt = typeof args.prompt === 'string' ? args.prompt : ''
          return t('webapi.flowSubagent', { name: prompt.match(/O-\d+/)?.[0] || (typeof args.name === 'string' ? args.name : node.label) })
        }
        case 'webapi_http': return httpSummary(node, t)
        case 'bash': return bashSummary(node)
        case 'webapi_authz_compare': {
          const args = isRecord(toolArgs(node)) ? toolArgs(node) as JSONRecord : {}
          const count = Array.isArray(args.variants) ? args.variants.length : 0
          return t('webapi.flowAuthzCompare', { count })
        }
        case 'webapi_finding': {
          const args = isRecord(toolArgs(node)) ? toolArgs(node) as JSONRecord : {}
          const content = isRecord(args.content) ? args.content : undefined
          const title = content && typeof content.title === 'string' ? content.title : firstString(args)
          return t('webapi.flowFinding', { title: truncate(title) })
        }
        case 'webapi_board_oracle':
        case 'webapi_board_map':
        case 'webapi_board_fact':
        case 'webapi_board_read': {
          const args = isRecord(toolArgs(node)) ? toolArgs(node) as JSONRecord : {}
          const board = boardSummary(name, args, t)
          if (board) return board
          break
        }
      }
      const args = toolArgs(node)
      const value = typeof args === 'string' ? args : firstString(args)
      return truncate(value || name)
    }
    if (node.item?.kind === 'assistant_response') {
      const response = node.item.response?.content || node.item.thinking || ''
      const line = firstLine(response)
      if (line) return truncate(line)
    }
    if (node.item?.kind === 'message') {
      const line = firstLine(node.item.content)
      if (line) return truncate(line)
    }
    const payload = node.record?.value.payload
    if (payload?.case === 'takeover') return truncate(payload.value.definition?.when || '')
    if (payload?.case === 'generation') return truncate(payload.value.error || t(node.label))
    if (node.kind === 'guardrail') {
      const awaiting = node.item?.kind === 'extension' && node.item.data.awaiting === true
      return t(awaiting ? 'webapi.flowGuardrailPending' : 'webapi.flowGuardrailSettled')
    }
    return truncate(node.literal ? node.label : t(node.label))
  } catch {
    return node.kind === 'tool' ? toolName(node) : ''
  }
}

/** 详情面板用：工具调用原始参数文本与结果文本（未解析）。 */
export function workflowToolArgumentsText(node: WorkflowNode): string {
  return toolArgsText(node)
}

export function workflowToolResultText(node: WorkflowNode): string {
  return toolResultText(node)
}

/**
 * 紧凑流程图把同一工具调用的“调用/结果”两张卡合并为调用卡。
 * 按 WorkflowNode id（workflow-view 已用 call id 构造）分组，保留调用卡，
 * 隐藏结果卡；指向/来自结果卡的边改接到调用卡，自环与重复边省略。
 */
export function mergeCompactControlCards(graph: { nodes: ControlNode[]; routes: ControlRoute[] }) {
  const groups = new Map<string, ControlNode[]>()
  for (const card of graph.nodes) {
    const key = card.node.id
    if (!groups.has(key)) groups.set(key, [])
    groups.get(key)!.push(card)
  }
  const remap = new Map<string, string>(), nodes: ControlNode[] = []
  for (const [key, cards] of groups) {
    const execution = cards.find(card => card.stage === 'execution')
    const feedback = cards.find(card => card.stage === 'feedback')
    if (execution && feedback && execution.node.kind === 'tool') {
      const frames = [...new Set(cards.flatMap(card => card.frames))]
      nodes.push({ ...execution, frames, state: feedback.state || execution.state })
      for (const card of cards) remap.set(card.id, execution.id)
    } else {
      for (const card of cards) { nodes.push(card); remap.set(card.id, card.id) }
    }
  }
  const routes = new Map<string, ControlRoute>()
  for (const route of graph.routes) {
    const source = remap.get(route.source), target = remap.get(route.target)
    if (!source || !target || source === target || !nodes.some(node => node.id === source) || !nodes.some(node => node.id === target)) continue
    const id = JSON.stringify([source, target])
    if (!routes.has(id)) routes.set(id, { ...route, id, source, target })
  }
  const ordered = [...nodes].sort((a, b) => a.timestamp - b.timestamp)
  for (const card of ordered) card.row = 0
  for (const card of ordered) for (const route of routes.values()) {
    if (route.target !== card.id) continue
    const source = ordered.find(candidate => candidate.id === route.source)
    if (source) card.row = Math.max(card.row, source.row + 1)
  }
  return { nodes: ordered, routes: [...routes.values()] }
}

/** 轮次标题“N 个步骤”的紧凑卡数（合并调用/结果后）。 */
export function compactControlCardCount(nodes: WorkflowNode[]): number {
  return mergeCompactControlCards(controlGraph(nodes)).nodes.length
}
