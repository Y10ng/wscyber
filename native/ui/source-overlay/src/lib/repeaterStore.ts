// R-RP Repeater 标签草稿：按任务存在 localStorage（key `wscyber.repeater.<taskId>`），
// 保存请求草稿、编码、原始字节（未编辑时逐字节发送）、最近一次证据 id/时间与选中标签，
// 不保存响应体。流量/漏洞卡“发送到重放”通过 insertRepeaterDraft 追加标签并广播事件，
// 已挂载的面板据此重新读取。

import type { RequestEncoding } from './repeaterEncoding'

export interface RepeaterDraft {
  /** 原始请求文本（请求行 + 头部 + 空行 + 正文），已按 encoding 解码。 */
  raw: string
  /** `scheme://host:port`；绝对 URL 请求行时可为空。 */
  target: string
  /** 来源原始请求字节（base64）；用户未改动编辑区时发送直接用。 */
  raw_base64?: string
  /** 编辑文本 ↔ 发送字节的编码，默认 UTF-8。 */
  encoding?: RequestEncoding
  /** 编辑区是否被用户改过；未改过且有原始字节时逐字节发送。 */
  dirty?: boolean
}

export interface RepeaterTab extends RepeaterDraft {
  id: string
  /** 最近一次发送产生的证据 id（localStorage 草稿用于刷新后重建响应）。 */
  last_evidence_id?: string
  /** 最近一次发送时间（ISO）。 */
  last_sent_at?: string
}

export interface RepeaterState {
  tabs: RepeaterTab[]
  activeId: string
}

export const REPEATER_CHANGED_EVENT = 'wscyber:repeater-changed'

const STORAGE_PREFIX = 'wscyber.repeater.'

export function repeaterStorageKey(taskId: string): string {
  return STORAGE_PREFIX + taskId
}

export function newRepeaterTab(draft: RepeaterDraft = { raw: '', target: '' }): RepeaterTab {
  return {
    id: `rp-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 8)}`,
    raw: draft.raw,
    target: draft.target,
    encoding: draft.encoding ?? 'utf-8',
    raw_base64: draft.raw_base64,
    dirty: draft.dirty,
  }
}

function optionalString(value: unknown): string | undefined {
  return typeof value === 'string' && value ? value : undefined
}

function sanitize(value: unknown): RepeaterState | null {
  if (!value || typeof value !== 'object') return null
  const record = value as Record<string, unknown>
  if (!Array.isArray(record.tabs)) return null
  const tabs: RepeaterTab[] = []
  for (const item of record.tabs) {
    if (!item || typeof item !== 'object') continue
    const tab = item as Record<string, unknown>
    if (typeof tab.id !== 'string' || !tab.id) continue
    tabs.push({
      id: tab.id,
      raw: typeof tab.raw === 'string' ? tab.raw : '',
      target: typeof tab.target === 'string' ? tab.target : '',
      encoding: tab.encoding === 'gbk' ? 'gbk' : 'utf-8',
      raw_base64: optionalString(tab.raw_base64),
      dirty: typeof tab.dirty === 'boolean' ? tab.dirty : undefined,
      last_evidence_id: optionalString(tab.last_evidence_id),
      last_sent_at: optionalString(tab.last_sent_at),
    })
  }
  if (tabs.length === 0) tabs.push(newRepeaterTab())
  const activeId = typeof record.activeId === 'string' && tabs.some((tab) => tab.id === record.activeId)
    ? record.activeId
    : tabs[0].id
  return { tabs, activeId }
}

export function readRepeaterState(taskId: string): RepeaterState {
  try {
    const raw = window.localStorage.getItem(repeaterStorageKey(taskId))
    if (raw) {
      const parsed = sanitize(JSON.parse(raw))
      if (parsed) return parsed
    }
  } catch { /* 非法 JSON / 无 localStorage：用空白标签 */ }
  const tab = newRepeaterTab()
  return { tabs: [tab], activeId: tab.id }
}

export function writeRepeaterState(taskId: string, state: RepeaterState): void {
  try {
    window.localStorage.setItem(repeaterStorageKey(taskId), JSON.stringify(state))
  } catch { /* 存储不可用时仅本页有效 */ }
}

function notifyChanged(taskId: string): void {
  try {
    window.dispatchEvent(new CustomEvent(REPEATER_CHANGED_EVENT, { detail: { taskId } }))
  } catch { /* 忽略事件失败 */ }
}

function fieldsFromDraft(draft: RepeaterDraft): Omit<RepeaterTab, 'id'> {
  return {
    raw: draft.raw,
    target: draft.target,
    encoding: draft.encoding ?? 'utf-8',
    raw_base64: draft.raw_base64,
    dirty: draft.dirty,
    // 新草稿覆盖旧响应来源（关闭旧证据绑定）。
    last_evidence_id: undefined,
    last_sent_at: undefined,
  }
}

/** 追加一个带草稿的标签并设为选中；返回新标签 id。
 * 当前只有一个从未编辑过的空白标签时复用它，避免“发送到重放”后留下空白标签。 */
export function insertRepeaterDraft(taskId: string, draft: RepeaterDraft): string {
  const state = readRepeaterState(taskId)
  const onlyBlank = state.tabs.length === 1
    && state.tabs[0].raw.trim() === ''
    && state.tabs[0].target.trim() === ''
  if (onlyBlank) {
    const tab = { ...state.tabs[0], ...fieldsFromDraft(draft) }
    writeRepeaterState(taskId, { tabs: [tab], activeId: tab.id })
    notifyChanged(taskId)
    return tab.id
  }
  const tab = newRepeaterTab(draft)
  const next: RepeaterState = { tabs: [...state.tabs, tab], activeId: tab.id }
  writeRepeaterState(taskId, next)
  notifyChanged(taskId)
  return tab.id
}
