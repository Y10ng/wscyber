// UI-RV2 区域全选：给只读内容容器启用“Ctrl/Cmd+A 只选本区域”。
// 容器可聚焦（细边框聚焦样式），焦点在容器内或鼠标悬停在容器上且当前焦点不在输入框/
// 文本域/可编辑元素时拦截默认全选，用 Selection.selectAllChildren 只选该容器内容。
// 多个容器同时存在时以“焦点所在 > 鼠标悬停”为准；都没有则不拦截。

import { useCallback, useEffect, useRef } from 'react'

interface ScopeEntry {
  node: HTMLElement | null
  hovering: boolean
}

const scopes = new Set<ScopeEntry>()

function isEditable(element: Element | null): boolean {
  if (!element) return false
  const tag = element.tagName
  if (tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT') return true
  return (element as HTMLElement).isContentEditable
}

function onDocumentKeyDown(event: KeyboardEvent): void {
  if (!(event.ctrlKey || event.metaKey) || event.altKey) return
  if (event.key.toLowerCase() !== 'a') return
  const active = document.activeElement
  if (isEditable(active)) return

  const entries = [...scopes]
  const focused = active ? entries.find((entry) => entry.node?.contains(active)) : undefined
  const target = focused ?? entries.find((entry) => entry.hovering)
  if (!target?.node) return

  event.preventDefault()
  const selection = window.getSelection()
  if (!selection) return
  selection.removeAllRanges()
  selection.selectAllChildren(target.node)
}

let listening = false

function ensureListener(): void {
  if (listening) return
  document.addEventListener('keydown', onDocumentKeyDown)
  listening = true
}

function maybeRemoveListener(): void {
  if (!listening || scopes.size > 0) return
  document.removeEventListener('keydown', onDocumentKeyDown)
  listening = false
}

export interface ScopedSelectBindings {
  ref: (node: HTMLElement | null) => void
  tabIndex: number
  className: string
  onMouseEnter: () => void
  onMouseLeave: () => void
}

/** 返回可直接展开到容器上的 ref / tabIndex / class / 鼠标进出绑定。 */
export function useScopedSelectAll(focusable = true): ScopedSelectBindings {
  const entryRef = useRef<ScopeEntry>({ node: null, hovering: false })

  useEffect(() => {
    const entry = entryRef.current
    scopes.add(entry)
    ensureListener()
    return () => {
      scopes.delete(entry)
      maybeRemoveListener()
    }
  }, [])

  const ref = useCallback((node: HTMLElement | null) => {
    entryRef.current.node = node
  }, [])
  const onMouseEnter = useCallback(() => { entryRef.current.hovering = true }, [])
  const onMouseLeave = useCallback(() => { entryRef.current.hovering = false }, [])

  return {
    ref,
    tabIndex: focusable ? 0 : -1,
    className: 'scoped-select',
    onMouseEnter,
    onMouseLeave,
  }
}
