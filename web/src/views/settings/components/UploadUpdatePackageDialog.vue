<script setup lang="ts">
// 上传更新包（#189，v4.0.5，仅二进制部署）。
// 机器连不上 GitHub 下载地址时，用户在别处下载好 Release 里本机平台的更新包，从这里上传；
// 服务端核对它与最新 Release 的 SHA-256 一致、并验证当前登录密码（开了两步验证再要验证码）后，照常替换并重启。
// 框自己不调更新接口，只收集文件和凭据交给 submit（由 useSettingsOverview 上传并接着跟进度）；
// 唯一例外是上传前查一次更新状态，已有更新在进行中就不上传、直接在框里提示。
// 两步验证的处理照抄 SecuritySwitchVerifyDialog：打开时查一次状态，服务端回 two_factor_required 时再补出验证码框。
import { computed, ref, watch } from 'vue'
import { ElMessage } from 'element-plus'
import { Upload } from '@element-plus/icons-vue'
import { securityApi } from '@/api/security'
import { systemApi, type PanelUpdateStatus } from '@/api/system'
import { useResponsive } from '@/composables/useResponsive'

const visible = defineModel<boolean>('visible', { required: true })

const props = defineProps<{
  /** 本机平台要下载的更新包文件名（检查更新时服务端给的 update_target.asset_name），可能为空 */
  assetName?: string
  /** 最新版本号（不带 v） */
  latestVersion?: string
  /** 最新 Release 的页面地址 */
  releaseUrl?: string
  /** 真正去上传；失败时把接口异常原样抛出来 */
  submit: (
    file: File,
    credentials: { password: string; totp_code?: string },
    onProgress: (percent: number) => void,
  ) => Promise<unknown>
}>()

const { dialogFullscreen } = useResponsive()

// 与后端 panelUpdateUploadMaxBytes 对齐
const MAX_UPLOAD_BYTES = 300 * 1024 * 1024

const fileInput = ref<HTMLInputElement | null>(null)
const selectedFile = ref<File | null>(null)
const password = ref('')
const totpCode = ref('')
const twoFAEnabled = ref(false)
const checking2FA = ref(false)
const submitting = ref(false)
const uploadPercent = ref(0)
// 上传前查更新状态中；以及「已有更新在进行中」时显示在框里的提示
const checkingUpdateStatus = ref(false)
const busyNotice = ref('')

// 更新阶段的中文名，与 UpdateProgressDialog 里二进制更新的叫法一致；不认识的阶段原样显示
const UPDATE_PHASE_LABELS: Record<string, string> = {
  preparing: '环境校验',
  downloading: '下载更新包',
  extracting: '解压校验',
  syncing: '同步模块目录',
  scheduling: '后台替换',
  restarting: '重启切换',
  running: '处理中',
}

const releasePageUrl = computed(() => props.releaseUrl || 'https://github.com/linzixuanzz/daidai-panel/releases/latest')

watch(visible, async (val) => {
  // 打开和关闭都清空：密码、验证码不在内存里多留，上次选的文件也不沿用
  selectedFile.value = null
  password.value = ''
  totpCode.value = ''
  uploadPercent.value = 0
  busyNotice.value = ''
  if (fileInput.value) fileInput.value.value = ''
  if (!val) return
  twoFAEnabled.value = false
  checking2FA.value = true
  try {
    const res = await securityApi.get2FAStatus()
    twoFAEnabled.value = !!res.data?.enabled
  } catch {
    // 查失败就先不显示验证码框；真开着的话，提交时服务端回 two_factor_required，再把框补出来
  } finally {
    checking2FA.value = false
  }
})

function onPickFile(event: Event) {
  const input = event.target as HTMLInputElement
  const file = input.files?.[0]
  if (!file) return
  const lower = file.name.toLowerCase()
  if (!lower.endsWith('.tar.gz') && !lower.endsWith('.tgz') && !lower.endsWith('.zip')) {
    ElMessage.warning('请选择 .tar.gz 或 .zip 更新包')
    input.value = ''
    return
  }
  if (file.size > MAX_UPLOAD_BYTES) {
    ElMessage.warning('更新包过大，上限 300 MB')
    input.value = ''
    return
  }
  selectedFile.value = file
}

function formatSize(bytes: number) {
  return `${(bytes / 1024 / 1024).toFixed(1)} MB`
}

async function handleConfirm() {
  if (submitting.value || checking2FA.value || checkingUpdateStatus.value) return
  if (!selectedFile.value) {
    ElMessage.warning('请先选择更新包文件')
    return
  }
  if (!password.value) {
    ElMessage.warning('请输入当前登录密码')
    return
  }
  const code = totpCode.value.trim()
  if (twoFAEnabled.value && !/^\d{6}$/.test(code)) {
    ElMessage.warning('请输入 6 位两步验证码')
    return
  }
  // 上传前先查一次更新状态：已有更新在跑（比如在线下载很慢）时服务端会 409，与其传完几十 MB 再被挡回，不如先在框里说清楚。
  // 查询失败不挡，照常上传，由服务端兜底判断。
  busyNotice.value = ''
  checkingUpdateStatus.value = true
  try {
    const res = await systemApi.updateStatus()
    const snapshot = (res?.data || {}) as PanelUpdateStatus
    if (snapshot.status === 'running' || snapshot.status === 'restarting') {
      const phase = snapshot.phase || snapshot.status
      const phaseText = UPDATE_PHASE_LABELS[phase] || phase
      busyNotice.value = `已有更新在进行中（当前阶段：${phaseText}），请等它结束后再上传`
      return
    }
  } catch {
    // 查不到状态就照常上传
  } finally {
    checkingUpdateStatus.value = false
  }
  submitting.value = true
  uploadPercent.value = 0
  try {
    await props.submit(
      selectedFile.value,
      {
        password: password.value,
        // 没开两步验证时不带 totp_code
        ...(twoFAEnabled.value ? { totp_code: code } : {}),
      },
      (percent) => { uploadPercent.value = percent },
    )
    visible.value = false
  } catch (err: any) {
    const errCode = err?.response?.data?.code
    if (errCode === 'two_factor_required') {
      twoFAEnabled.value = true
    } else if (errCode === 'invalid_password' || errCode === 'password_required') {
      password.value = ''
    } else if (twoFAEnabled.value) {
      // 验证码可能已被服务端用掉（一个码只能用一次），清空等用户换新码
      totpCode.value = ''
    }
    uploadPercent.value = 0
    ElMessage.error(err?.response?.data?.error || err?.message || '上传更新包失败')
  } finally {
    submitting.value = false
  }
}
</script>

<template>
  <el-dialog
    v-model="visible"
    title="上传更新包"
    width="520px"
    :fullscreen="dialogFullscreen"
    :close-on-click-modal="false"
    :close-on-press-escape="!submitting"
    :show-close="!submitting"
    append-to-body
  >
    <div class="upload-intro">
      <p>
        适用于本机连不上 GitHub 下载地址的情况：先在能访问 GitHub 的设备上下载
        <template v-if="assetName"><b>{{ assetName }}</b></template>
        <template v-else>与本机平台对应的更新包（Linux 为 daidai-linux-架构.tar.gz，Windows 为 daidai-windows-amd64.zip）</template>
        ，再在这里上传。
      </p>
      <p class="upload-intro__hint">
        下载地址：
        <a :href="releasePageUrl" target="_blank" rel="noopener noreferrer">
          {{ latestVersion ? `v${latestVersion} 的 Release 页` : '最新 Release 页' }}
        </a>
        。只接受与最新版官方文件校验值一致的包，不要解压或改名后再打包。上传后面板会自动替换程序并重启，配置与数据目录保持不动。
      </p>
    </div>

    <!-- 已有更新在进行中时不上传，在这里说明原因 -->
    <el-alert
      v-if="busyNotice"
      class="upload-busy"
      type="warning"
      :title="busyNotice"
      :closable="false"
      show-icon
    />

    <el-form
      :label-width="dialogFullscreen ? 'auto' : '96px'"
      :label-position="dialogFullscreen ? 'top' : 'right'"
      @submit.prevent
    >
      <el-form-item label="更新包" required>
        <div class="upload-file">
          <el-button :icon="Upload" :disabled="submitting" @click="fileInput?.click()">选择文件</el-button>
          <span v-if="selectedFile" class="upload-file__name">{{ selectedFile.name }}（{{ formatSize(selectedFile.size) }}）</span>
          <span v-else class="upload-file__empty">.tar.gz 或 .zip，最大 300 MB</span>
          <input ref="fileInput" type="file" accept=".gz,.tgz,.zip" style="display: none" @change="onPickFile" />
        </div>
      </el-form-item>
      <el-form-item label="当前密码" required>
        <el-input
          v-model="password"
          type="password"
          show-password
          autocomplete="current-password"
          placeholder="当前登录账号的密码"
          :disabled="submitting"
          @keyup.enter="handleConfirm"
        />
      </el-form-item>
      <el-form-item v-if="twoFAEnabled" label="两步验证码" required>
        <el-input
          v-model="totpCode"
          maxlength="6"
          inputmode="numeric"
          autocomplete="one-time-code"
          placeholder="认证器里的 6 位数字"
          :disabled="submitting"
          @keyup.enter="handleConfirm"
        />
      </el-form-item>
    </el-form>

    <!-- 上传进度：传完后服务端还要核对校验值、查 Release，所以 100% 之后按钮仍在加载 -->
    <div v-if="submitting" class="upload-progress">
      <el-progress :percentage="uploadPercent" :stroke-width="6" />
      <span class="upload-progress__text">{{ uploadPercent >= 100 ? '上传完成，正在核对校验值…' : '正在上传…' }}</span>
    </div>

    <template #footer>
      <el-button :disabled="submitting" @click="visible = false">取消</el-button>
      <el-button
        type="primary"
        :loading="submitting || checking2FA || checkingUpdateStatus"
        :disabled="submitting || checking2FA || checkingUpdateStatus"
        @click="handleConfirm"
      >上传并更新</el-button>
    </template>
  </el-dialog>
</template>

<style scoped lang="scss">
.upload-intro {
  margin-bottom: 16px;
  font-size: 13px;
  line-height: 1.65;
  color: var(--el-text-color-primary);

  p {
    margin: 0 0 6px;
  }

  a {
    color: var(--dd-accent-ink);
  }
}

.upload-intro__hint {
  color: var(--el-text-color-secondary);
  font-size: 12px;
}

.upload-busy {
  margin-bottom: 16px;
}

.upload-file {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
  min-width: 0;
}

.upload-file__name {
  font-size: 13px;
  word-break: break-all;
}

.upload-file__empty {
  font-size: 12px;
  color: var(--el-text-color-secondary);
}

.upload-progress {
  display: flex;
  flex-direction: column;
  gap: 4px;
}

.upload-progress__text {
  font-size: 12px;
  color: var(--el-text-color-secondary);
}
</style>
