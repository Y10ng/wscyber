import type { Plugin } from 'cordis'
import { ShellUiPlugin } from './shell'
import { ScanAdvertisementPlugin, ScanProtocolPlugin } from './scan'
import { ApplicationProtocolPlugin } from './protocol'
import { ToolsUiPlugin, AgentsUiPlugin, SettingsUiPlugin, ObservabilityUiPlugin, ReflexUiPlugin, IOAUiPlugin } from './panels'
import { ScanRendererPlugin, AgentRendererPlugin, JEVRendererPlugin } from './conversation'
import type { AppPlugin } from '../runtime/services'

// 平台默认模型设置只属于管理员；普通用户走侧栏“配置→我的模型”，不注册齿轮与设置窗口。
// 认证 Hub 按会话代际重建，因此 apply 时的角色在本次运行树生命周期内稳定。
const AdminSettingsUiPlugin: AppPlugin = {
  name: 'settings-ui-admin-gate',
  inject: ['auth', 'slots', 'panels'],
  apply(ctx) {
    if (ctx.auth.getSnapshot().session?.user.role !== 'admin') return
    ctx.plugin(SettingsUiPlugin)
  },
}

// Add a plugin here to contribute application UI. App and cyber-ui need no edits.
export const frontendPlugins: readonly Plugin[] = [
  ApplicationProtocolPlugin, ShellUiPlugin, ReflexUiPlugin, ObservabilityUiPlugin, IOAUiPlugin, AgentsUiPlugin, ToolsUiPlugin, AdminSettingsUiPlugin,
  ScanAdvertisementPlugin, ScanProtocolPlugin, ScanRendererPlugin, AgentRendererPlugin, JEVRendererPlugin,
]
