<script setup lang="ts">
import { computed, ref } from 'vue'
import { ElMessage } from 'element-plus'
import { Connection, DocumentCopy } from '@element-plus/icons-vue'
import { copyText } from '@/utils/clipboard'
import type { SecuritySwitchUpdate } from '@/api/system'
import type { McpConfigFields } from '../useSettingsConfig'
import SecuritySwitchVerifyDialog from './SecuritySwitchVerifyDialog.vue'

const props = defineProps<{
  configsLoading: boolean
  form: McpConfigFields
  /** useSettingsConfig 的 saveSecuritySwitches：调 PUT /system/security-switches 并把最终状态写回表单，失败时抛异常 */
  onSaveSecuritySwitches: (payload: SecuritySwitchUpdate) => Promise<unknown>
}>()

type McpSwitchKey = 'mcp_enabled' | 'mcp_allow_mutations' | 'mcp_allow_exec'

const SWITCH_LABELS: Record<McpSwitchKey, string> = {
  mcp_enabled: 'MCP 服务',
  mcp_allow_mutations: '允许写入',
  mcp_allow_exec: '允许执行代码类工具'
}

// v4.0.4 起三个开关都是「安全开关」：拨动即保存，没有「保存配置」按钮。
// 开关只按 form 显示（不用 v-model），保存成功后由 saveSecuritySwitches 把服务端最终状态写回 form，
// 所以验证框里点取消时什么都不用回滚，开关自己就还是关的。
// 父开关关着时子开关一律显示为关（服务端关父开关时本来也会把子开关一并关掉，这里兜住老数据）
const mutationsOn = computed(() => props.form.mcp_enabled && props.form.mcp_allow_mutations)
const execOn = computed(() => mutationsOn.value && props.form.mcp_allow_exec)

// 正在保存的那个开关，转圈并挡住重复点击
const savingKey = ref<McpSwitchKey | ''>('')
// 打开开关要先过验证框：记下这次要打开哪一个，验证通过后带着凭据一起提交
const verifyVisible = ref(false)
const pendingKey = ref<McpSwitchKey>('mcp_enabled')
const pendingLabels = computed(() => [SWITCH_LABELS[pendingKey.value]])

async function handleSwitch(key: McpSwitchKey, value: string | number | boolean) {
  if (savingKey.value) return
  if (value) {
    pendingKey.value = key
    verifyVisible.value = true
    return
  }
  // 关闭不需要验证，直接保存
  savingKey.value = key
  try {
    await props.onSaveSecuritySwitches({ [key]: false })
    ElMessage.success(`已关闭${SWITCH_LABELS[key]}`)
  } catch (err: any) {
    ElMessage.error(err?.response?.data?.error || '保存失败')
  } finally {
    savingKey.value = ''
  }
}

async function submitEnable(credentials: { password: string; totp_code?: string }) {
  const key = pendingKey.value
  // 打开父开关时，把显示为关的子开关显式带成 false：老版本关 MCP 时不会顺带关「允许写入」，
  // 库里可能留着 mcp_enabled=false、mcp_allow_mutations=true，只发 { mcp_enabled: true } 会让写入档跟着悄悄生效，
  // 而验证框和安全提醒里只写了「MCP 服务」。这样保存后的状态与用户在卡片上看到的一致
  const payload: SecuritySwitchUpdate = { [key]: true }
  if (key === 'mcp_enabled') {
    payload.mcp_allow_mutations = false
    payload.mcp_allow_exec = false
  } else if (key === 'mcp_allow_mutations') {
    payload.mcp_allow_exec = false
  }
  savingKey.value = key
  try {
    await props.onSaveSecuritySwitches({ ...payload, ...credentials })
  } finally {
    savingKey.value = ''
  }
}

function handleEnableSuccess() {
  ElMessage.success(`已开启${SWITCH_LABELS[pendingKey.value]}`)
}

// 完整用法（建应用与勾选权限、stdio 方式、工具清单）只在 docs/mcp.md 维护一份，卡片只放最常用的 HTTP 写法并链过去。
const MCP_DOC_URL = 'https://github.com/linzixuanzz/daidai-panel/blob/main/docs/mcp.md'

// 面板接口与页面同源（请求基址是 /api，接口文档页也按 window.location.origin 拼地址），
// 所以连接地址就是当前页面的 origin + /api/v1/mcp。
const endpointUrl = `${window.location.origin}/api/v1/mcp`

// 与 docs/mcp.md「HTTP 方式」的配置示例同一形状（HTTP + Basic），只把地址换成当前面板的。
const clientConfigExample = JSON.stringify(
  {
    mcpServers: {
      'daidai-panel': {
        url: endpointUrl,
        headers: {
          Authorization: 'Basic <base64(app_key:app_secret)>'
        }
      }
    }
  },
  null,
  2
)

async function handleCopy(text: string, successMessage: string) {
  try {
    await copyText(text)
    ElMessage.success(successMessage)
  } catch {
    ElMessage.error('复制失败，请检查浏览器权限或站点访问方式')
  }
}
</script>

<template>
  <el-card shadow="never" v-loading="configsLoading">
    <template #header>
      <div class="card-header">
        <span class="card-title"><el-icon><Connection /></el-icon> MCP 服务</span>
      </div>
    </template>

    <el-alert type="info" :closable="false" style="margin-bottom: 16px">
      <template #title>
        开启后，Claude、Cursor 等支持 MCP 的 AI 客户端可以连上面板查任务、看日志。
        MCP 只接受「开放 API」页面创建的应用凭据（Basic app_key:app_secret 或应用令牌），不接受网页 / APP 的登录令牌；
        应用还要单独勾选「MCP 接入」权限（勾了「全部」也不算），能访问哪些模块由应用勾选的其它权限决定。
        AI 通过 MCP 拿到的环境变量值一律遮蔽，需要明文请在网页端查看；
        日志和运行输出里出现的变量值（不少于 8 个字符）也会换成 ******，但防不住脚本故意绕过。
      </template>
    </el-alert>

    <div class="config-section">
      <h4 class="section-title">服务开关</h4>
      <div class="form-field">
        <div class="switch-item">
          <span class="switch-label">启用 MCP 服务</span>
          <el-switch
            :model-value="form.mcp_enabled"
            :loading="savingKey === 'mcp_enabled'"
            :disabled="configsLoading || (!!savingKey && savingKey !== 'mcp_enabled')"
            inline-prompt
            active-text="开"
            inactive-text="关"
            @update:model-value="(value: string | number | boolean) => handleSwitch('mcp_enabled', value)"
          />
        </div>
        <span class="form-hint">
          关闭时所有连接都会被拒绝，下面两项也会一起关闭。拨动即保存、立即生效；开启时需要验证当前密码。
        </span>
      </div>
      <div class="form-field">
        <div class="switch-item">
          <span class="switch-label">允许写入</span>
          <el-switch
            :model-value="mutationsOn"
            :loading="savingKey === 'mcp_allow_mutations'"
            :disabled="!form.mcp_enabled || configsLoading || (!!savingKey && savingKey !== 'mcp_allow_mutations')"
            inline-prompt
            active-text="开"
            inactive-text="关"
            @update:model-value="(value: string | number | boolean) => handleSwitch('mcp_allow_mutations', value)"
          />
        </div>
        <span v-if="form.mcp_enabled" class="form-hint">
          关闭时 AI 只能查询；打开后还能运行和停止任务、增删改环境变量、拉取和删除订阅、删除 / 改名 / 移动 / 复制脚本文件、发通知、创建备份。
          写入档不能改 NODE_OPTIONS、PATH、LD_* 这类会改变脚本运行方式的变量。关闭时「允许执行代码类工具」也会一起关闭。
        </span>
        <span v-else class="form-hint">需要先启用 MCP 服务，这一项才会生效。</span>
      </div>
      <div class="form-field">
        <div class="switch-item">
          <span class="switch-label">允许执行代码类工具</span>
          <el-switch
            :model-value="execOn"
            :loading="savingKey === 'mcp_allow_exec'"
            :disabled="!mutationsOn || configsLoading || (!!savingKey && savingKey !== 'mcp_allow_exec')"
            inline-prompt
            active-text="开"
            inactive-text="关"
            @update:model-value="(value: string | number | boolean) => handleSwitch('mcp_allow_exec', value)"
          />
        </div>
        <span v-if="mutationsOn" class="form-hint">
          包括执行代码片段（run_code）、运行 / 保存 / 回滚脚本、新建和修改任务、新建和修改订阅，
          以及修改 NODE_OPTIONS 这类影响运行时的环境变量。打开它就等于允许 AI 在面板所在的服务器上执行任意代码。
          运行输出里的环境变量值会隐藏，但防不住脚本故意把值编码后输出或发到外网，请只交给信任的 AI。
        </span>
        <span v-else class="form-hint">需要先打开「允许写入」，这一项才会生效。</span>
      </div>
    </div>

    <div class="config-section">
      <h4 class="section-title">连接方式</h4>
      <div class="form-field form-field--wide">
        <label>连接地址</label>
        <el-input :model-value="endpointUrl" readonly class="mcp-endpoint-input">
          <template #append>
            <el-button
              :icon="DocumentCopy"
              aria-label="复制连接地址"
              @click="handleCopy(endpointUrl, '连接地址已复制')"
            />
          </template>
        </el-input>
        <span class="form-hint">
          按你当前访问面板的地址生成。AI 客户端要填它能访问到的地址，经反向代理或内网穿透访问时请换成对应地址。
        </span>
      </div>
      <div class="form-field form-field--wide">
        <div class="field-label-row">
          <label>客户端配置示例</label>
          <el-button text type="primary" size="small" @click="handleCopy(clientConfigExample, '配置示例已复制')">
            <el-icon><DocumentCopy /></el-icon>复制
          </el-button>
        </div>
        <pre class="mcp-config-example">{{ clientConfigExample }}</pre>
        <span class="form-hint">
          把 &lt;base64(app_key:app_secret)&gt; 换成应用凭据「app_key:app_secret」的 Base64 编码。
          生成 Base64 的命令、只支持命令行方式（stdio）的客户端怎么连、全部工具清单，见
          <a :href="MCP_DOC_URL" target="_blank" rel="noopener noreferrer">MCP 使用说明</a>。
        </span>
      </div>
    </div>

    <el-alert
      type="warning"
      show-icon
      :closable="false"
      title="打开任意一项都会向默认通知渠道推送安全提醒。打开写入后，AI 能运行任务、改写环境变量；打开执行代码类工具后，AI 能在服务器上执行任意代码。请只把勾了「MCP 接入」的应用凭据交给完全信任的客户端，不用时请关闭。"
    />

    <SecuritySwitchVerifyDialog
      v-model:visible="verifyVisible"
      :enabling="pendingLabels"
      :submit="submitEnable"
      @success="handleEnableSuccess"
    />
  </el-card>
</template>

<style scoped lang="scss">
@use './config-card-shared.scss' as *;

// 地址和配置示例比普通输入框长，放宽到一行能完整显示常见地址
.form-field--wide {
  max-width: 640px;
}

.mcp-endpoint-input :deep(.el-input__inner) {
  font-family: var(--dd-font-mono);
}

.field-label-row {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
  margin-bottom: 8px;

  label {
    margin-bottom: 0;
  }
}

.mcp-config-example {
  margin: 0;
  padding: 12px 14px;
  overflow-x: auto;
  border: 1px solid var(--el-border-color-lighter);
  // 独立的代码块（四周留白、不贴边）→ surface 档
  border-radius: var(--dd-radius-surface);
  background: var(--el-fill-color-lighter);
  color: var(--el-text-color-primary);
  font-family: var(--dd-font-mono);
  font-size: 12px;
  line-height: 1.6;
  white-space: pre;
}

.form-hint a {
  color: var(--dd-accent-ink);
  text-decoration: none;

  &:hover {
    text-decoration: underline;
  }
}
</style>
