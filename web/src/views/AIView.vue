<script setup lang="ts">
// AI 配置切换:一条记录 = 一份能直接落盘的供应商配置。切过去就是把它写回
// ~/.claude/settings.json 或 ~/.codex/config.toml + auth.json,CLI 下次启动自己读到。
import { computed, onMounted, ref, watch } from 'vue'
import {
  NAutoComplete, NButton, NDropdown, NEmpty, NIcon, NInput, NModal, NPopconfirm, NSelect, NSpin, useMessage,
} from 'naive-ui'
import { AddOutline, EllipsisHorizontalOutline, SearchOutline, TrashOutline } from '@vicons/ionicons5'
import { api, type AiApp, type AiProvider } from '@/api/client'
import {
  PI_API_CHOICES, categoryLabel, presetsFor, readFields, writeField, type FieldName,
} from '@/config/aiPresets'
import { conversionProviders, convertAiConfig, type ConversionApi } from '@/config/aiConvert'

// 三套 CLI 各有各的配置落点。
const APPS: { value: AiApp; label: string }[] = [
  { value: 'claude', label: 'Claude Code' },
  { value: 'codex', label: 'Codex' },
  { value: 'pi', label: 'Pi' },
]

const message = useMessage()
const app = ref<AiApp>('claude')
const providers = ref<AiProvider[]>([])
const loading = ref(false)
const busy = ref('')
const importInput = ref<HTMLInputElement | null>(null)

const editModal = ref(false)
// 转换草稿可以属于另一个客户端,未保存前不切换列表标签。
const editApp = ref<AiApp>('claude')
const convertedFrom = ref('')
const editId = ref('')
const editName = ref('')
const editCategory = ref('custom')
const editSite = ref('')
const presetName = ref<string | null>(null)
const apiKey = ref('')
const modelName = ref('')
const baseUrl = ref('')
const configText = ref('')
const authText = ref('')
// pi 的接口协议(走哪套 wire api),只有 pi 这档显示;写回 models.json 的 provider.api。
const piApi = ref('openai-completions')
const saving = ref(false)
// 回填输入框时置位,挡住下面的 watcher 把刚解析出来的值又原样写回正文。
const syncing = ref(false)
const fetchingModels = ref(false)
const availableModels = ref<string[]>([])
const modelQuery = ref('')
let modelFetchEpoch = 0
const modelOptions = computed(() => {
  const query = modelQuery.value.trim().toLowerCase()
  return availableModels.value
    .filter((value) => value.toLowerCase().includes(query))
    .map((value) => ({ label: value, value }))
})

function clearModels() {
  modelFetchEpoch++
  fetchingModels.value = false
  availableModels.value = []
  modelQuery.value = ''
}

async function fetchModelList() {
  if (fetchingModels.value) return
  // 从正文读取当前接口与 Key,转换草稿的客户端可能与列表标签不同。
  const fields = readFields(editApp.value, configText.value, authText.value)
  const endpoint = fields.baseUrl.trim()
  const key = fields.key.trim()
  if (!endpoint || !key) {
    message.warning('请先填写接口地址和 API Key')
    return
  }
  const epoch = ++modelFetchEpoch
  availableModels.value = []
  modelQuery.value = ''
  fetchingModels.value = true
  try {
    const useAnthropic = editApp.value === 'claude' || (editApp.value === 'pi' && fields.api === 'anthropic-messages')
    const result = await api.aiModels({ app: useAnthropic ? 'claude' : editApp.value, baseUrl: endpoint, apiKey: key })
    if (epoch !== modelFetchEpoch) return
    availableModels.value = result.models
    message.success(`已获取 ${result.models.length} 个模型`)
  } catch (e: any) {
    if (epoch === modelFetchEpoch) message.error(e?.message || '获取模型列表失败')
  } finally {
    if (epoch === modelFetchEpoch) fetchingModels.value = false
  }
}

const convertModal = ref(false)
const convertSource = ref<AiProvider | null>(null)
const convertTarget = ref<AiApp>('codex')
const convertPiApi = ref<ConversionApi>('openai-responses')
const convertProvider = ref('')
const convertProviderOptions = ref<{ value: string; label: string }[]>([])
const convertTargetOptions = computed(() => APPS.filter((a) => a.value !== convertSource.value?.app))
const conversionWarnings = ref<string[]>([])

const keyHint = `供应商的 API Key;留空则不写(用官方登录态 / 环境变量)`
const baseUrlHint = `供应商给的接口地址,如 https://api.example.com`
// claude 一个模型名要钉四个字段(含 haiku/sonnet/opus 别名),这个框一填全改到。
const modelHint = computed(() =>
  editApp.value === 'claude'
    ? `一次填好 4 个模型字段(含 haiku/sonnet/opus 别名);留空则不钉模型`
    : `钉死模型名;留空则不钉模型,跟 CLI 默认走`,
)

const activeApp = computed(() => APPS.find((a) => a.value === app.value) ?? APPS[0])
const editingApp = computed(() => APPS.find((a) => a.value === editApp.value) ?? APPS[0])

const presetOptions = computed(() =>
  presetsFor(editApp.value).map((p) => ({
    label: `${p.name} · ${categoryLabel(p.category)}`,
    value: p.name,
  })),
)

// 便捷框始终显示;接口协议只有 pi 这档有。n-select 的 options 联合类型挑剔,
// 摊成最朴素的 {label,value} 再喂进去。
const apiOptions = PI_API_CHOICES.map((c) => ({ label: c.label, value: c.value }))

// syncInputsFromText 打开弹窗 / 套预设后,从正文解析出四个字段回填输入框;
// 期间 syncing 置位,挡住 watcher 反向写回。
function syncInputsFromText() {
  syncing.value = true
  const f = readFields(editApp.value, configText.value, authText.value)
  baseUrl.value = f.baseUrl
  apiKey.value = f.key
  modelName.value = f.model
  piApi.value = f.api || 'openai-completions'
  syncing.value = false
}

// 改任一便捷框就把那个字段直接写回正文(正文是唯一真相源)。syncing 期间不写,
// 避免回填时把刚读出来的值又塞一遍、顺带重排 JSON。
// 同步 watch 才能在回填时看见 syncing=true,避免草稿初始化后反写正文。
watch(baseUrl, (v) => applyField('baseUrl', v), { flush: 'sync' })
watch(apiKey, (v) => applyField('key', v), { flush: 'sync' })
watch(modelName, (v) => applyField('model', v), { flush: 'sync' })
watch(piApi, (v) => applyField('api', v), { flush: 'sync' })
function applyField(field: FieldName, v: string) {
  if (syncing.value) return
  const r = writeField(editApp.value, field, v, configText.value, authText.value)
  configText.value = r.config
  authText.value = r.auth
}

// 当前生效的排最前,切换时不用满屏找。
const sorted = computed(() =>
  providers.value.slice().sort((a, b) => Number(b.isCurrent) - Number(a.isCurrent)),
)

// 卡片不多,但名字一半是英文一半是中文,配多了只有滚屏找。按名字和端点一起过滤,
// 类别标签也参与匹配 —— 用户看到的字都能搜到。
const searchQ = ref('')
const filtered = computed(() => {
  const q = searchQ.value.trim().toLowerCase()
  if (!q) return sorted.value
  return sorted.value.filter((p) =>
    [p.name, categoryLabel(p.category), baseUrlOf(p), modelOf(p)]
      .join('\n').toLowerCase().includes(q),
  )
})
let loadGeneration = 0
async function load() {
  const generation = ++loadGeneration
  const requestedApp = app.value
  loading.value = true
  try {
    const r = await api.aiProviders(requestedApp)
    if (generation === loadGeneration) providers.value = r.providers || []
  } catch (e: any) {
    if (generation === loadGeneration) message.error(e?.message || '加载失败')
  } finally {
    if (generation === loadGeneration) loading.value = false
  }
}

// baseUrlOf 卡片上那行摘要。取不到就是官方那档 —— 官方本来就不配 base_url。
function baseUrlOf(p: AiProvider): string {
  const cfg = p.config as any
  if (p.app === 'claude') return cfg?.env?.ANTHROPIC_BASE_URL || '官方直连'
  if (p.app === 'pi') return piFirstProvider(cfg)?.baseUrl || '官方登录'
  const m = String(cfg?.config || '').match(/^[ \t]*base_url[ \t]*=[ \t]*"([^"]*)"/m)
  return m ? m[1] : '官方登录'
}

// modelOf 钉死的模型名,没钉就跟着 CLI 默认走,那行直接不显示。
// codex 的 model_provider / model_reasoning_effort 不会误命中:model 后面紧跟的是下划线。
function modelOf(p: AiProvider): string {
  const cfg = p.config as any
  if (p.app === 'claude') return String(cfg?.env?.ANTHROPIC_MODEL || '')
  if (p.app === 'pi') return String(piFirstProvider(cfg)?.models?.[0]?.id || '')
  const m = String(cfg?.config || '').match(/^[ \t]*model[ \t]*=[ \t]*"([^"]*)"/m)
  return m ? m[1] : ''
}

// piFirstProvider models.json 里第一个 provider 配置,摘要行只拿它展示;
// 官方那档只写 auth.json、models 为空,这里取不到就当官方。
function piFirstProvider(cfg: any): any {
  const providers = cfg?.models?.providers
  if (!providers || typeof providers !== 'object') return null
  const first = Object.values(providers)[0]
  return first ?? null
}

function resetForm(target: AiApp = app.value) {
  clearModels()
  editApp.value = target
  convertedFrom.value = ''
  conversionWarnings.value = []
  editId.value = ''
  editName.value = ''
  editCategory.value = 'custom'
  editSite.value = ''
  presetName.value = null
  configText.value = target === 'claude' ? JSON.stringify({ env: {} }, null, 2) : ''
  authText.value = target === 'claude' ? '' : '{}'
  syncInputsFromText()
}

function fillForm(p: AiProvider) {
  const cfg = p.config as any
  if (p.app === 'claude') {
    configText.value = JSON.stringify(cfg ?? {}, null, 2)
  } else if (p.app === 'pi') {
    // pi 的正文框装 models.json,auth.json 单独一框,与 codex 一个套路。
    configText.value = cfg?.models ? JSON.stringify(cfg.models, null, 2) : ''
    authText.value = JSON.stringify(cfg?.auth ?? {}, null, 2)
  } else {
    configText.value = String(cfg?.config || '')
    authText.value = JSON.stringify(cfg?.auth ?? {}, null, 2)
  }
  syncInputsFromText()
}
function openCreate() {
  resetForm()
  editModal.value = true
}

function openEdit(p: AiProvider) {
  resetForm(p.app)
  editId.value = p.id
  editName.value = p.name
  editCategory.value = p.category
  editSite.value = p.websiteUrl
  fillForm(p)
  editModal.value = true
}

// openCopy 拿现成的改一版:清掉 id 就变成新增,名字先给个不撞的。
function openCopy(p: AiProvider) {
  openEdit(p)
  editId.value = ''
  editName.value = `${p.name} 副本`
}

function openConvert(p: AiProvider) {
  try {
    const options = conversionProviders(p)
    convertSource.value = p
    convertProviderOptions.value = options
    convertProvider.value = options[0]?.value || ''
    convertTarget.value = p.app === 'claude' ? 'codex' : 'claude'
    convertPiApi.value = 'openai-responses'
    convertModal.value = true
  } catch (e: any) {
    message.error(e?.message || '源配置无法转换')
  }
}

function generateConversion() {
  const source = convertSource.value
  if (!source) return
  try {
    const result = convertAiConfig(source, convertTarget.value, {
      piApi: convertPiApi.value, providerId: convertProvider.value || undefined,
    })
    resetForm(convertTarget.value)
    editName.value = `${source.name} (${editingApp.value.label})`
    editCategory.value = source.category
    editSite.value = source.websiteUrl
    fillForm({ ...source, app: convertTarget.value, config: result.config })
    convertedFrom.value = source.name
    conversionWarnings.value = result.warnings
    convertModal.value = false
    editModal.value = true
  } catch (e: any) {
    message.error(e?.message || '转换失败')
  }
}

function applyPreset(name: string | null) {
  const p = presetsFor(editApp.value).find((x) => x.name === name)
  if (!p) return
  clearModels()
  editName.value = p.name
  editCategory.value = p.category
  editSite.value = p.websiteUrl
  configText.value = p.config
  authText.value = p.auth ?? ''
  // 预设正文里已经是具体值,解析出来回填四个框;Key 预设里是空的,等用户填。
  syncInputsFromText()
}

// buildConfig 把编辑框拼成后端要的载荷。正文就是真相源,直接解析,不再替换占位符。
function buildConfig(): unknown {
  const conf = configText.value
  if (editApp.value === 'claude') return JSON.parse(conf.trim() || '{}')
  const auth = authText.value.trim()
  // pi 的正文是 models.json(JSON),codex 的是 config.toml(原样字符串)。
  if (editApp.value === 'pi') {
    return { auth: auth ? JSON.parse(auth) : {}, models: conf.trim() ? JSON.parse(conf) : {} }
  }
  return { auth: auth ? JSON.parse(auth) : {}, config: conf }
}
async function save() {
  if (!editName.value.trim()) {
    message.warning('请填配置名')
    return
  }
  let config: unknown
  try {
    config = buildConfig()
  } catch (e: any) {
    message.error(`JSON 格式不对: ${e?.message || e}`)
    return
  }
  saving.value = true
  try {
    const body = {
      app: editApp.value,
      name: editName.value.trim(),
      category: editCategory.value,
      websiteUrl: editSite.value,
      config,
    }
    if (editId.value) await api.aiProviderUpdate({ ...body, id: editId.value })
    else await api.aiProviderCreate(body)
    editModal.value = false
    message.success(convertedFrom.value ? '转换配置已保存,原配置保持不变' : '已保存')
    if (app.value !== editApp.value) {
      providers.value = []
      searchQ.value = ''
      app.value = editApp.value // watcher 加载目标列表;不自动设为当前
    } else {
      await load()
    }
  } catch (e: any) {
    message.error(e?.message || '保存失败')
  } finally {
    saving.value = false
  }
}

async function switchTo(p: AiProvider) {
  busy.value = p.id
  try {
    await api.aiSwitch(app.value, p.id)
    message.success(`已切到 ${p.name},配置文件写好了`)
    await load()
  } catch (e: any) {
    message.error(e?.message || '切换失败')
  } finally {
    busy.value = ''
  }
}

// applyNow 把当前这份重新写一遍,不管文件在不在、被谁改过。后端切到"已经是当前"
// 的那份时不做回填,正好就是用库里的内容盖掉文件 —— 复用同一个接口。
async function applyNow(p: AiProvider) {
  busy.value = p.id
  try {
    await api.aiSwitch(app.value, p.id)
    message.success(`已按 ${p.name} 重写配置文件`)
    await load()
  } catch (e: any) {
    message.error(e?.message || '写入失败')
  } finally {
    busy.value = ''
  }
}

async function remove(p: AiProvider) {
  try {
    await api.aiProviderDelete(app.value, p.id)
    message.success('已删除')
    await load()
  } catch (e: any) {
    message.error(e?.message || '删除失败')
  }
}
function onImportPick(ev: Event) {
  const input = ev.target as HTMLInputElement
  const f = input.files?.[0]
  if (!f) return
  api.aiImport(f)
    .then(async (r) => {
      if (!r.ok) throw new Error((await r.text()) || '导入失败')
      message.success('导入完成')
      await load()
    })
    .catch((e: any) => message.error(e?.message || '导入失败'))
    .finally(() => { input.value = '' })
}

function providerActions(p: AiProvider) {
  return [
    { label: '复制配置', key: 'copy' },
    { label: '转换配置', key: 'convert' },
    ...(p.websiteUrl ? [{ label: '打开官网', key: 'website' }] : []),
  ]
}

function runProviderAction(key: string | number, p: AiProvider) {
  if (key === 'copy') openCopy(p)
  else if (key === 'convert') openConvert(p)
  else if (key === 'website') window.open(p.websiteUrl, '_blank', 'noopener,noreferrer')
}

watch(app, load)
watch(() => {
  const fields = readFields(editApp.value, configText.value, authText.value)
  return JSON.stringify([editApp.value, fields.baseUrl, fields.key, fields.api])
}, clearModels, { flush: 'sync' })
watch(editModal, (open) => { if (!open) clearModels() })
onMounted(load)
</script>

<template>
  <div class="page-content ai-page">
    <div class="ai-head">
      <div>
        <h2>AI 配置</h2>
        <p class="ai-subtitle">管理接口与模型配置</p>
      </div>
      <n-button size="small" type="primary" @click="openCreate">
        <template #icon><n-icon :component="AddOutline" :size="16" /></template>
        新增配置
      </n-button>
    </div>

    <div class="ai-bar">
      <!-- 切换条自己画:naive-ui 里没有内容的 n-tab-pane 会渲染成一个没有文字的标签,
           整条切换器等于消失了(见 tabs/src/Tabs.mjs 对空 slot 的归一化)。 -->
      <div class="ai-switch" role="tablist" aria-label="AI 客户端">
        <button v-for="a in APPS" :key="a.value" type="button" role="tab" class="ai-seg"
          :class="{ on: app === a.value }" :aria-selected="app === a.value" @click="app = a.value">
          {{ a.label }}
        </button>
      </div>
      <div class="ai-tools">
        <n-button class="ai-btn" size="tiny" secondary @click="importInput?.click()">导入</n-button>
        <n-button class="ai-btn" size="tiny" secondary tag="a" :href="api.aiExportUrl()" download>导出</n-button>
      </div>
    </div>
    <input ref="importInput" type="file" accept=".json,application/json" class="ai-file"
      @change="onImportPick" />

    <n-input v-model:value="searchQ" size="small" clearable :placeholder="`搜索 ${activeApp.label} 配置`"
      class="ai-search" :input-props="{ 'aria-label': '搜索配置' }">
      <template #prefix><n-icon :component="SearchOutline" :size="16" /></template>
    </n-input>

    <n-spin :show="loading">
      <n-empty v-if="!providers.length" :description="`还没有 ${activeApp.label} 的配置`" class="ai-empty">
        <template #extra>
          <n-button size="small" @click="openCreate">从预设建一份</n-button>
        </template>
      </n-empty>
      <n-empty v-else-if="!filtered.length" description="没有匹配的配置" class="ai-empty" />
      <div v-else class="ai-grid">
        <div v-for="p in filtered" :key="p.id" class="ai-card" :class="{ on: p.isCurrent }">
          <div class="ai-top">
            <span class="ai-name">{{ p.name }}</span>
            <span v-if="p.isCurrent" class="ai-current">当前配置</span>
            <span class="ai-category">{{ categoryLabel(p.category) }}</span>
          </div>
          <div class="ai-meta">
            <div class="ai-row">
              <span class="ai-k">端点</span><span class="ai-v" :title="baseUrlOf(p)">{{ baseUrlOf(p) }}</span>
            </div>
            <div v-if="modelOf(p)" class="ai-row">
              <span class="ai-k">模型</span><span class="ai-v" :title="modelOf(p)">{{ modelOf(p) }}</span>
            </div>
          </div>
          <div class="ai-ops">
            <n-button v-if="!p.isCurrent" class="ai-btn" size="tiny" type="primary" secondary
              :loading="busy === p.id" @click="switchTo(p)">
              设为当前
            </n-button>
            <n-button v-else class="ai-btn" size="tiny" secondary :loading="busy === p.id"
              title="用这份记录重写配置文件,覆盖机器上的改动" @click="applyNow(p)">
              重新应用
            </n-button>
            <n-button class="ai-btn" size="tiny" quaternary @click="openEdit(p)">编辑</n-button>
            <div class="ai-ops-spacer"></div>
            <n-dropdown trigger="click" :options="providerActions(p)" @select="(key) => runProviderAction(key, p)">
              <n-button class="ai-btn ai-icon-btn" size="tiny" quaternary
                :aria-label="`${p.name}的更多操作`" title="更多操作">
                <template #icon><n-icon :component="EllipsisHorizontalOutline" :size="16" /></template>
              </n-button>
            </n-dropdown>
            <n-popconfirm @positive-click="remove(p)">
              <template #trigger>
                <n-button class="ai-btn ai-icon-btn" size="tiny" quaternary type="error"
                  :aria-label="`删除${p.name}`" title="删除配置">
                  <template #icon><n-icon :component="TrashOutline" :size="16" /></template>
                </n-button>
              </template>
              删除“{{ p.name }}”？真实配置文件保持原样。
            </n-popconfirm>
          </div>
        </div>
      </div>
    </n-spin>
    <n-modal v-model:show="editModal" preset="card" :title="convertedFrom ? `转换为 ${editingApp.label}` : editId ? '编辑配置' : '新增配置'"
      class="ai-modal">
      <div v-if="convertedFrom" class="ai-conversion-note">
        从 {{ convertedFrom }} 生成新配置,原配置不会修改;保存后仍需点“设为当前”才会生效。
        <div v-for="warning in conversionWarnings" :key="warning" class="ai-conversion-warning">{{ warning }}</div>
      </div>
      <div class="form ai-edit-form">
        <div class="ai-section-title">基本信息</div>
        <label for="ai-provider-preset">预设</label>
        <n-select v-model:value="presetName" :options="presetOptions" clearable
          :input-props="{ id: 'ai-provider-preset' }"
          :placeholder="`选一个 ${editingApp.label} 供应商自动填好,也可以全手填`" @update:value="applyPreset" />
        <label for="ai-provider-name">配置名</label>
        <n-input v-model:value="editName" :input-props="{ id: 'ai-provider-name' }" placeholder="如 Kimi / 公司代理" />
        <div class="ai-section-title">接口连接</div>
        <template v-if="editApp === 'pi'">
          <label>接口协议</label>
          <n-select v-model:value="piApi" :options="apiOptions" />
          <div class="ai-hint">选 Claude(Anthropic Messages)时,接口地址要填供应商的 /anthropic 端点。</div>
        </template>
        <label for="ai-provider-url">接口地址</label>
        <n-input v-model:value="baseUrl" :input-props="{ id: 'ai-provider-url' }" :placeholder="baseUrlHint" />
        <label for="ai-provider-key">API Key</label>
        <n-input v-model:value="apiKey" :input-props="{ id: 'ai-provider-key' }" type="password" show-password-on="click" :placeholder="keyHint" />
        <label for="ai-provider-model">模型</label>
        <div class="ai-model-field">
          <n-auto-complete v-if="availableModels.length" v-model:value="modelName" class="ai-model-input"
            :input-props="{ id: 'ai-provider-model' }" :options="modelOptions" :get-show="() => true" placeholder="留空使用默认模型"
            @update:value="modelQuery = $event || ''" @focus="modelQuery = ''" @select="modelQuery = ''" />
          <n-input v-else v-model:value="modelName" class="ai-model-input"
            :input-props="{ id: 'ai-provider-model' }" placeholder="留空使用默认模型" />
          <n-button secondary :loading="fetchingModels" @mousedown.prevent
            @click="fetchModelList">获取模型列表</n-button>
        </div>
        <div class="ai-hint">{{ modelHint }}</div>
        <div class="ai-section-title">配置文件</div>
        <template v-if="editApp === 'claude'">
          <label>settings.json</label>
          <n-input v-model:value="configText" type="textarea" :autosize="{ minRows: 8, maxRows: 20 }"
            class="mono" />
        </template>
        <template v-else>
          <label>{{ editApp === 'pi' ? 'models.json' : 'config.toml' }}</label>
          <n-input v-model:value="configText" type="textarea" :autosize="{ minRows: 8, maxRows: 20 }"
            class="mono" />
          <label>auth.json</label>
          <n-input v-model:value="authText" type="textarea" :autosize="{ minRows: 3, maxRows: 8 }" class="mono" />
          <div class="ai-hint">
            {{ editApp === 'pi'
              ? '留空或写成空对象就不动 auth.json —— 官方 OAuth 登录态也存在这个文件里。'
              : '留空或写成空对象就不动 auth.json —— 官方 ChatGPT 的登录态也存在这个文件里。' }}
          </div>
        </template>
        <label>官网(可选)</label>
        <n-input v-model:value="editSite" placeholder="https://…" />
      </div>
      <template #footer>
        <div class="ai-foot">
          <n-button @click="editModal = false">取消</n-button>
          <n-button type="primary" :loading="saving" @click="save">保存</n-button>
        </div>
      </template>
    </n-modal>

    <n-modal v-model:show="convertModal" preset="card" title="转换配置" class="ai-modal">
      <div class="form">
        <div class="ai-hint">源配置:{{ convertSource?.name }}</div>
        <template v-if="convertProviderOptions.length > 1">
          <label>源供应商</label>
          <n-select v-model:value="convertProvider" :options="convertProviderOptions" />
        </template>
        <label>目标客户端</label>
        <n-select v-model:value="convertTarget" :options="convertTargetOptions" />
        <template v-if="convertTarget === 'pi'">
          <label>Pi 接口协议</label>
          <n-select v-model:value="convertPiApi" :options="apiOptions" />
        </template>
      </div>
      <template #footer>
        <div class="ai-foot">
          <n-button @click="convertModal = false">取消</n-button>
          <n-button type="primary" @click="generateConversion">生成配置</n-button>
        </div>
      </template>
    </n-modal>

  </div>
</template>

<style scoped>
.ai-page { line-height: 1.6; line-break: strict; }
.ai-head { display: flex; align-items: center; justify-content: space-between; gap: 16px; }
.ai-head h2 { margin: 0; font-size: 20px; font-weight: 600; }
.ai-subtitle { margin: 4px 0 0; font-size: 13px; color: var(--lr-fg-muted); }
.ai-head > .n-button { flex: none; color: #fff; }
.ai-bar { display: flex; align-items: center; justify-content: space-between; gap: 12px; flex-wrap: wrap; margin: 24px 0 16px; border-bottom: 1px solid var(--lr-border); }
.ai-tools { display: flex; gap: 8px; }
.ai-file { display: none; }
.ai-search { max-width: 360px; margin-bottom: 20px; }

.ai-switch { display: inline-flex; gap: 16px; }
.ai-seg {
  appearance: none; border: 0; border-bottom: 2px solid transparent; background: transparent; cursor: pointer;
  font: inherit; font-size: 14px; font-weight: 500; color: var(--lr-fg-muted);
  min-height: 44px; padding: 0 4px;
}
.ai-seg.on { color: var(--lr-accent); border-bottom-color: var(--lr-accent); }
.ai-seg:focus-visible { outline: 2px solid var(--lr-accent); outline-offset: -2px; border-radius: 4px; }

.ai-empty { padding: 40px 0; }

.ai-grid { display: grid; grid-template-columns: repeat(auto-fill, minmax(min(100%, 320px), 1fr)); gap: 16px; }
.ai-card {
  position: relative; min-width: 0;
  display: flex; flex-direction: column; gap: 16px; padding: 20px;
  background: var(--lr-bg-elevated); border: 1px solid var(--lr-border);
  border-radius: 12px;
}
.ai-card.on::before { content: ''; position: absolute; left: 0; top: 20px; bottom: 20px; width: 2px; border-radius: 2px; background: var(--lr-accent); }
.ai-top { display: flex; align-items: baseline; gap: 8px; flex-wrap: wrap; }
.ai-name { min-width: 0; font-weight: 600; font-size: 15px; margin-right: auto; overflow-wrap: anywhere; }
.ai-current { font-size: 12px; color: var(--lr-accent); }
.ai-category { font-size: 12px; color: var(--lr-fg-muted); }
.ai-meta { display: flex; flex-direction: column; gap: 8px; min-height: 48px; }
.ai-row { display: grid; grid-template-columns: 28px minmax(0, 1fr); align-items: baseline; gap: 12px; font-size: 12px; }
.ai-k { flex: none; color: var(--lr-fg-muted); }
.ai-v { min-width: 0; font-family: ui-monospace, SFMono-Regular, Consolas, monospace; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.ai-ops { display: flex; align-items: center; gap: 4px; flex-wrap: wrap; margin-top: auto; padding-top: 12px; border-top: 1px solid var(--lr-border); }
.ai-ops-spacer { flex: 1; }
.ai-btn { min-height: 32px; height: 32px; padding: 0 8px; border-radius: 8px; }
.ai-icon-btn { width: 32px; padding: 0; }

.ai-hint { font-size: 12px; color: var(--lr-fg-muted); line-height: 1.5; }
.ai-conversion-note { margin-bottom: 12px; font-size: 12px; color: var(--lr-fg-muted); line-height: 1.6; }
.ai-conversion-warning { color: var(--lr-accent); margin-top: 4px; }
.form { display: flex; flex-direction: column; gap: 8px; min-width: 0; }
.form label { margin-top: 8px; font-size: 13px; color: var(--lr-fg-muted); }
.form label:first-child { margin-top: 0; }
.ai-section-title { margin-top: 16px; padding-top: 16px; border-top: 1px solid var(--lr-border); font-size: 14px; font-weight: 600; }
.ai-section-title:first-child { margin-top: 0; padding-top: 0; border-top: 0; }
.ai-model-field { display: flex; align-items: center; gap: 8px; min-width: 0; }
.ai-model-input { flex: 1; min-width: 0; }
.ai-model-field > .n-button { flex: none; padding: 0 12px; }
.ai-foot { display: flex; justify-content: flex-end; gap: 8px; }
:global(.n-card.n-modal.ai-modal) { width: min(680px, calc(100vw - 32px)); max-height: calc(100dvh - 48px); overflow: hidden; border-radius: 16px; background: var(--lr-bg-elevated); color: var(--lr-fg); }
:global(.n-card.n-modal.ai-modal > .n-card-header) { flex: none; padding: 20px; }
/* Naive UI 的内容区是独立块 n-card-content,由它在弹窗内部滚动。 */
:global(.n-card.n-modal.ai-modal > .n-card-content) { min-height: 0; padding: 0 20px 20px; overflow-y: auto; overscroll-behavior: contain; }
:global(.n-card.n-modal.ai-modal > .n-card__footer) { flex: none; padding: 16px 20px; border-top: 1px solid var(--lr-border); }
:global(.ai-modal .n-button--primary-type:not(.n-button--secondary):not(.n-button--disabled)) { color: #fff; }
.mono :deep(textarea) { font-family: ui-monospace, SFMono-Regular, Consolas, monospace; font-size: 13px; line-height: 1.6; }
@media (max-width: 480px) {
  .ai-head { align-items: flex-start; gap: 12px; }
  .ai-subtitle { max-width: 160px; }
  .ai-switch { gap: 12px; }
  .ai-bar { gap: 8px; margin-top: 16px; }
  .ai-search { max-width: none; }
  .ai-card { padding: 16px; }
  .ai-tools { gap: 4px; margin-left: auto; }
}
@media (pointer: coarse) {
  .ai-btn { min-height: 44px; }
  .ai-icon-btn { width: 40px; }
}
</style>
