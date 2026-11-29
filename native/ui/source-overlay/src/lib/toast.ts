import { useSyncExternalStore } from 'react'

// 全局短提示（P6b）：改口令成功后 AppRuntime 会因会话 generation 变化重建
// 已登录服务树，侧栏组件随之重挂载；提示放在模块级，跨重挂载仍可见。
type Listener = () => void
const listeners = new Set<Listener>()
let message = ''
let timer: ReturnType<typeof setTimeout> | undefined

function emit() {
  for (const listener of [...listeners]) listener()
}

export function showToast(text: string, durationMs = 2600) {
  message = text
  if (timer !== undefined) clearTimeout(timer)
  timer = setTimeout(() => { message = ''; timer = undefined; emit() }, durationMs)
  emit()
}

function subscribe(listener: Listener) {
  listeners.add(listener)
  return () => { listeners.delete(listener) }
}

export function useToastMessage(): string {
  return useSyncExternalStore(subscribe, () => message, () => message)
}
