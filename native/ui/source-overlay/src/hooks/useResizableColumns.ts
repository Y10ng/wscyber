import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import type { PointerEvent as ReactPointerEvent } from 'react'

export interface ResizableColumn {
  key: string
  defaultWidth: number
  minWidth: number
}

export interface UseResizableColumnsResult {
  /** 当前每列宽（px） */
  widths: Record<string, number>
  /** 各列宽之和（作为表格 minWidth，路径弹性列不在 colgroup 设宽） */
  totalWidth: number
  resizingKey: string | null
  startResize: (key: string, event: ReactPointerEvent<HTMLElement>) => void
  /** 键盘 ±16 */
  nudge: (key: string, delta: number) => void
  /** 双击：按内容宽（+16 余量，最大 600） */
  autoFit: (key: string, contentWidth: number) => void
  isDefault: boolean
  reset: () => void
}

const MAX_WIDTH = 1200
const AUTOFIT_MAX_WIDTH = 600
const AUTOFIT_PADDING = 16

function clampWidth(value: number, minWidth: number, maxWidth = MAX_WIDTH): number {
  return Math.min(maxWidth, Math.max(minWidth, value))
}

function defaultWidths(columns: ResizableColumn[]): Record<string, number> {
  const next: Record<string, number> = {}
  for (const column of columns) next[column.key] = clampWidth(column.defaultWidth, column.minWidth)
  return next
}

// 读 localStorage：缺失/非法 JSON/非数值都回默认；每列夹在 [minWidth, 1200]。
function readWidths(storageKey: string, columns: ResizableColumn[]): Record<string, number> {
  const next = defaultWidths(columns)
  try {
    const raw = window.localStorage.getItem(storageKey)
    if (!raw) return next
    const parsed: unknown = JSON.parse(raw)
    if (typeof parsed !== 'object' || parsed === null || Array.isArray(parsed)) return next
    const stored = parsed as Record<string, unknown>
    for (const column of columns) {
      const value = stored[column.key]
      if (typeof value === 'number' && Number.isFinite(value)) {
        next[column.key] = clampWidth(value, column.minWidth)
      }
    }
  } catch { /* 非法 JSON 或无 localStorage：用默认 */ }
  return next
}

function writeWidths(storageKey: string, widths: Record<string, number>) {
  try {
    window.localStorage.setItem(storageKey, JSON.stringify(widths))
  } catch { /* 写失败不影响调整 */ }
}

/**
 * 列宽调整：拖动 / 键盘 / 双击贴合，按 storageKey 持久化到 localStorage。
 * 拖动期间用 requestAnimationFrame 合并 setState，pointerup 时写存储。
 */
export function useResizableColumns(storageKey: string, columns: ResizableColumn[]): UseResizableColumnsResult {
  // 列定义由调用方以模块常量传入；用 ref 读取，避免事件闭包拿到旧值。
  const columnsRef = useRef(columns)
  columnsRef.current = columns
  const storageKeyRef = useRef(storageKey)
  storageKeyRef.current = storageKey

  const [widths, setWidthsState] = useState<Record<string, number>>(() => readWidths(storageKey, columns))
  const widthsRef = useRef(widths)
  const [resizingKey, setResizingKey] = useState<string | null>(null)
  const finishDragRef = useRef<(() => void) | null>(null)

  const setWidths = useCallback((next: Record<string, number>, persist: boolean) => {
    widthsRef.current = next
    setWidthsState(next)
    if (persist) writeWidths(storageKeyRef.current, next)
  }, [])

  const setOne = useCallback((key: string, value: number, persist: boolean) => {
    const column = columnsRef.current.find((item) => item.key === key)
    if (!column) return
    setWidths({ ...widthsRef.current, [key]: clampWidth(value, column.minWidth) }, persist)
  }, [setWidths])

  // 卸载时若仍在拖动，恢复 body 样式并落盘，避免留下 col-resize 光标。
  useEffect(() => () => { finishDragRef.current?.() }, [])

  const startResize = useCallback((key: string, event: ReactPointerEvent<HTMLElement>) => {
    if (event.button !== 0) return
    const column = columnsRef.current.find((item) => item.key === key)
    if (!column) return
    // 不 preventDefault：保留双击（dblclick）用于按内容贴合。
    event.stopPropagation()
    const handle = event.currentTarget
    const startX = event.clientX
    const startWidth = widthsRef.current[key] ?? column.defaultWidth
    const previousCursor = document.body.style.cursor
    const previousUserSelect = document.body.style.userSelect
    document.body.style.cursor = 'col-resize'
    document.body.style.userSelect = 'none'
    setResizingKey(key)
    try { handle.setPointerCapture(event.pointerId) } catch { /* 不支持捕获时仍可拖 */ }

    let frame = 0
    let pendingWidth = startWidth
    let finished = false

    const flush = () => {
      frame = 0
      setOne(key, pendingWidth, false)
    }
    const onPointerMove = (moveEvent: PointerEvent) => {
      pendingWidth = clampWidth(startWidth + moveEvent.clientX - startX, column.minWidth)
      if (!frame) frame = window.requestAnimationFrame(flush)
    }
    const finish = () => {
      if (finished) return
      finished = true
      handle.removeEventListener('pointermove', onPointerMove)
      handle.removeEventListener('pointerup', finish)
      handle.removeEventListener('pointercancel', finish)
      if (frame) { window.cancelAnimationFrame(frame); frame = 0 }
      document.body.style.cursor = previousCursor
      document.body.style.userSelect = previousUserSelect
      setResizingKey(null)
      finishDragRef.current = null
      setOne(key, pendingWidth, true)
    }

    finishDragRef.current = finish
    handle.addEventListener('pointermove', onPointerMove)
    handle.addEventListener('pointerup', finish)
    handle.addEventListener('pointercancel', finish)
  }, [setOne])

  const nudge = useCallback((key: string, delta: number) => {
    const column = columnsRef.current.find((item) => item.key === key)
    if (!column) return
    setOne(key, (widthsRef.current[key] ?? column.defaultWidth) + delta, true)
  }, [setOne])

  const autoFit = useCallback((key: string, contentWidth: number) => {
    const column = columnsRef.current.find((item) => item.key === key)
    if (!column) return
    setOne(key, clampWidth(contentWidth + AUTOFIT_PADDING, column.minWidth, AUTOFIT_MAX_WIDTH), true)
  }, [setOne])

  const reset = useCallback(() => {
    try { window.localStorage.removeItem(storageKeyRef.current) } catch { /* 忽略 */ }
    const next = defaultWidths(columnsRef.current)
    widthsRef.current = next
    setWidthsState(next)
  }, [])

  const totalWidth = useMemo(
    () => columns.reduce((sum, column) => sum + (widths[column.key] ?? column.defaultWidth), 0),
    [columns, widths],
  )
  const isDefault = useMemo(
    () => columns.every((column) => (widths[column.key] ?? column.defaultWidth) === column.defaultWidth),
    [columns, widths],
  )

  return { widths, totalWidth, resizingKey, startResize, nudge, autoFit, isDefault, reset }
}
