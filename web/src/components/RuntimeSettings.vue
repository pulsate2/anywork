<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref } from 'vue'
import { NButton, NEmpty, NInput, NSpin, NTag, useMessage } from 'naive-ui'
import { api, type StartupStatus } from '@/api/client'

const message = useMessage()
const loading = ref(true)
const loaded = ref(false)
const loadError = ref('')
const saving = ref(false)
const readonly = ref(false)
const startupCommand = ref('')
let rowId = 0
const envRows = ref<{ id: number; key: string; value: string }[]>([])
const status = ref<StartupStatus | null>(null)
const statusError = ref('')
const refreshing = ref(false)
const disabled = computed(() => readonly.value || saving.value || !loaded.value)
const stateLabels: Record<StartupStatus['state'], string> = {
  disabled: '本次启动未配置命令', readonly: '只读模式已跳过', pending: '等待执行',
  running: '执行中', succeeded: '执行成功', failed: '执行失败',
}
const stateType = computed(() => status.value?.state === 'failed' ? 'error'
  : status.value?.state === 'succeeded' ? 'success'
  : status.value?.state === 'running' ? 'info' : 'default')
let statusTimer: number | undefined
let disposed = false

async function loadConfig() {
  loading.value = true
  loadError.value = ''
  try {
    const config = await api.runtimeSettings()
    startupCommand.value = config.startupCommand
    envRows.value = Object.entries(config.terminalEnv).sort(([a], [b]) => a.localeCompare(b))
      .map(([key, value]) => ({ id: rowId++, key, value }))
    readonly.value = config.readonly
    loaded.value = true
  } catch (e: any) {
    loadError.value = e?.message || '读取设置失败'
  } finally {
    loading.value = false
  }
}

async function save() {
  if (disabled.value) return
  const env = new Map<string, string>()
  for (const row of envRows.value) {
    const key = row.key.trim()
    if (!key && !row.value) continue
    if (!/^[A-Za-z_][A-Za-z0-9_]*$/.test(key)) {
      message.error('变量名只能包含字母、数字、下划线，且不能以数字开头')
      return
    }
    if (env.has(key)) { message.error(`环境变量 ${key} 重复`); return }
    env.set(key, row.value)
  }
  saving.value = true
  try {
    await api.saveRuntimeSettings({ startupCommand: startupCommand.value, terminalEnv: Object.fromEntries(env) })
    message.success('已保存：启动命令下次重启生效，环境变量对新终端生效')
  } catch (e: any) {
    message.error(e?.message || '保存失败')
  } finally {
    saving.value = false
  }
}

function stopStatusTimer() { window.clearTimeout(statusTimer); statusTimer = undefined }
async function refreshStatus() {
  stopStatusTimer()
  if (disposed || refreshing.value || document.hidden) return
  refreshing.value = true
  try {
    status.value = await api.startupStatus()
    statusError.value = ''
  } catch (e: any) {
    statusError.value = e?.message || '读取启动日志失败'
  } finally {
    refreshing.value = false
    if (!disposed && !document.hidden && (!status.value || ['pending', 'running'].includes(status.value.state))) {
      statusTimer = window.setTimeout(refreshStatus, 2000)
    }
  }
}
function onVisibility() {
  if (document.hidden) stopStatusTimer()
  else refreshStatus()
}
function formatTime(time: string) { return new Date(time).toLocaleString() }

onMounted(() => {
  loadConfig()
  refreshStatus()
  document.addEventListener('visibilitychange', onVisibility)
})
onUnmounted(() => {
  disposed = true
  stopStatusTimer()
  document.removeEventListener('visibilitychange', onVisibility)
})
</script>

<template>
  <n-spin :show="loading">
    <div class="runtime-settings">
      <div v-if="loadError" class="load-error" role="alert">
        <span>{{ loadError }}</span>
        <n-button size="small" @click="loadConfig">重新加载</n-button>
      </div>
      <p v-if="readonly" class="hint">当前为只读模式，无法修改设置，服务启动时会跳过启动命令。</p>

      <section class="runtime-panel">
        <h3><label for="startup-command">启动命令</label></h3>
        <p class="hint">每次 AnyWork 服务启动时执行一次。保存后下次重启生效，留空可禁用。</p>
        <n-input v-model:value="startupCommand" type="textarea"
          :autosize="{ minRows: 3, maxRows: 12 }" :disabled="disabled"
          :input-props="{ id: 'startup-command', spellcheck: false }" placeholder="输入服务启动时需要执行的命令，支持多行" />
        <p class="hint">使用 sh 执行；Windows 优先使用 PowerShell，未安装时使用 cmd。工作目录为服务根目录{{ status?.directory ? `：${status.directory}` : '' }}。</p>
        <p class="hint">命令在后台执行，输出见下方日志。命令中设置的环境变量仅在该命令及其子进程中生效。</p>
      </section>

      <section class="runtime-panel">
        <div class="panel-heading">
          <h3>终端初始环境变量</h3>
          <n-button size="small" :disabled="disabled" @click="envRows.push({ id: rowId++, key: '', value: '' })">添加变量</n-button>
        </div>
        <p class="hint">在服务进程环境的基础上新增或覆盖变量，保存后对新建终端生效；已有会话保持原有环境。</p>
        <div v-if="envRows.length" class="env-list">
          <div v-for="(row, index) in envRows" :key="row.id" class="env-row">
            <n-input v-model:value="row.key" :disabled="disabled" placeholder="变量名，如 HTTP_PROXY"
              :input-props="{ 'aria-label': `第 ${index + 1} 个环境变量名`, spellcheck: false, autocapitalize: 'off' }" />
            <n-input v-model:value="row.value" :disabled="disabled" type="password" show-password-on="click"
              placeholder="变量值，留空表示空字符串"
              :input-props="{ 'aria-label': `第 ${index + 1} 个环境变量值`, autocomplete: 'off', spellcheck: false }" />
            <n-button size="small" quaternary type="error" :disabled="disabled"
              :aria-label="`删除第 ${index + 1} 个环境变量`" @click="envRows.splice(index, 1)">删除</n-button>
          </div>
        </div>
        <n-empty v-else size="small" description="未配置额外环境变量" class="env-empty" />
        <p class="hint">值按原样传入，无需加引号，也不会展开 $PATH 等变量。TERM 固定为 xterm；Shell 自身的启动脚本仍可修改环境。</p>
      </section>

      <div class="save-row">
        <n-button type="primary" :disabled="disabled" :loading="saving" @click="save">保存设置</n-button>
      </div>

      <section class="runtime-panel">
        <div class="panel-heading">
          <h3>本次服务启动日志</h3>
          <n-button size="small" :loading="refreshing" @click="refreshStatus">刷新</n-button>
        </div>
        <div v-if="status" class="status-row">
          <n-tag size="small" :type="stateType" :bordered="false">{{ stateLabels[status.state] }}</n-tag>
          <span v-if="status.exitCode !== undefined" class="hint">退出码：{{ status.exitCode }}</span>
          <span v-if="status.startedAt" class="hint">开始：{{ formatTime(status.startedAt) }}</span>
          <span v-if="status.finishedAt" class="hint">结束：{{ formatTime(status.finishedAt) }}</span>
        </div>
        <p v-if="statusError || status?.error" class="error" role="alert">{{ statusError || status?.error }}</p>
        <pre class="startup-log" aria-live="polite">{{ status?.log || '暂无输出' }}</pre>
        <p class="hint">显示本次启动的执行结果，保留最近 64 KB 输出；服务重启后重置。</p>
      </section>
    </div>
  </n-spin>
</template>

<style scoped>
.runtime-settings { display: grid; gap: 16px; width: min(100%, 880px); }
.runtime-panel { min-width: 0; padding: 20px; border: 1px solid var(--lr-border); border-radius: 10px; background: var(--lr-bg-elevated); }
h3 { margin: 0; font-size: 15px; font-weight: 500; }
.hint { margin: 10px 0; color: var(--lr-fg-muted); font-size: 12px; line-height: 1.6; overflow-wrap: anywhere; }
.hint:last-child { margin-bottom: 0; }
.panel-heading, .status-row, .load-error { display: flex; align-items: center; flex-wrap: wrap; gap: 8px 12px; }
.panel-heading { justify-content: space-between; }
.status-row { margin: 12px 0; }
.status-row .hint { margin: 0; }
.env-list { display: grid; gap: 10px; }
.env-row { display: grid; grid-template-columns: minmax(0, 1fr) minmax(0, 1.5fr) auto; align-items: center; gap: 8px; }
.env-empty { padding: 16px 0; }
.save-row { display: flex; justify-content: flex-start; }
.error, .load-error { color: var(--lr-danger); font-size: 13px; overflow-wrap: anywhere; }
.startup-log { max-height: 320px; overflow: auto; margin: 12px 0 0; padding: 12px; border: 1px solid var(--lr-border); border-radius: 8px; background: var(--lr-bg); font: 12px/1.6 ui-monospace, SFMono-Regular, Consolas, monospace; white-space: pre-wrap; overflow-wrap: anywhere; }
@media (max-width: 520px) {
  .runtime-panel { padding: 16px; }
  .env-row { grid-template-columns: minmax(0, 1fr) auto; }
  .env-row > :first-child { grid-column: 1 / -1; }
}
</style>
