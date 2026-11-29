<script setup lang="ts">
// v4.0.4「安全开关」的身份验证框，MCP 服务卡与任务运行卡（系统命令行开关）共用。
// 只在「打开」某个安全开关时弹：输入当前登录密码，账号开了两步验证再加 6 位验证码；关闭开关不经过这里。
// 框自己不调接口，只收集凭据交给 submit（由卡片拼上要改的开关后调 PUT /system/security-switches），
// 并按服务端的错误码决定补出验证码框、清空输入还是只提示。
// 请求拦截器（api/request.ts）不会对 400 / 403 / 429 全局弹提示，所以错误只在这里弹一次。
import { ref, watch } from 'vue'
import { ElMessage } from 'element-plus'
import { Lock } from '@element-plus/icons-vue'
import { securityApi } from '@/api/security'
import { useResponsive } from '@/composables/useResponsive'

const visible = defineModel<boolean>('visible', { required: true })

const props = defineProps<{
  /** 这次要打开的开关名称，例如 ['MCP 服务']，显示在说明里让用户知道自己在确认什么 */
  enabling: string[]
  /** 带上凭据真正去保存；失败时把接口异常原样抛出来 */
  submit: (credentials: { password: string; totp_code?: string }) => Promise<unknown>
}>()

const emit = defineEmits<{ (e: 'success'): void }>()

const { dialogFullscreen } = useResponsive()

const password = ref('')
const totpCode = ref('')
// 当前账号开没开两步验证：开了就多填一个验证码（服务端要求）
const twoFAEnabled = ref(false)
const checking2FA = ref(false)
const submitting = ref(false)

watch(visible, async (val) => {
  if (!val) {
    // 关框就清掉，密码和验证码不在内存里多留
    password.value = ''
    totpCode.value = ''
    return
  }
  password.value = ''
  totpCode.value = ''
  twoFAEnabled.value = false
  // 每次打开都重新查一次两步验证状态（可能刚在别处开 / 关过）
  checking2FA.value = true
  try {
    const res = await securityApi.get2FAStatus()
    twoFAEnabled.value = !!res.data?.enabled
  } catch {
    // 查失败就先不显示验证码框；真开着的话，提交时服务端回 two_factor_required，下面据此再把框补出来
  } finally {
    checking2FA.value = false
  }
})

async function handleConfirm() {
  if (submitting.value || checking2FA.value) return
  if (!password.value) {
    ElMessage.warning('请输入当前登录密码')
    return
  }
  const code = totpCode.value.trim()
  if (twoFAEnabled.value && !/^\d{6}$/.test(code)) {
    ElMessage.warning('请输入 6 位两步验证码')
    return
  }
  submitting.value = true
  try {
    await props.submit({
      password: password.value,
      // 没开两步验证时不带 totp_code 这个键
      ...(twoFAEnabled.value ? { totp_code: code } : {})
    })
    visible.value = false
    emit('success')
  } catch (err: any) {
    const errCode = err?.response?.data?.code
    if (errCode === 'two_factor_required') {
      // 打开时没查到「已开启两步验证」（状态刚变或查询失败），服务端说要验证码：把验证码框补出来
      twoFAEnabled.value = true
    } else if (errCode === 'invalid_password' || errCode === 'password_required') {
      password.value = ''
    } else if (twoFAEnabled.value) {
      // 其余失败（验证码错、组合不合法、次数过多等）时验证码可能已被服务端用掉（一个码只能用一次），清空等用户换新码
      totpCode.value = ''
    }
    ElMessage.error(err?.response?.data?.error || '保存失败')
  } finally {
    submitting.value = false
  }
}
</script>

<template>
  <el-dialog
    v-model="visible"
    title="验证身份"
    width="460px"
    :fullscreen="dialogFullscreen"
    :close-on-click-modal="false"
    append-to-body
  >
    <div class="verify-intro">
      <el-icon class="verify-intro__icon"><Lock /></el-icon>
      <div>
        <div>
          你正在开启：<b>{{ props.enabling.join('、') }}</b>
        </div>
        <div class="verify-intro__hint">
          这是能直接操作面板与服务器的高危功能。为确认是你本人操作，请输入当前登录密码；开启后会向默认通知渠道推送一条安全提醒。
        </div>
      </div>
    </div>
    <!-- 回车提交只靠两个输入框的 @keyup.enter：只有一个密码框时浏览器会对表单做隐式提交，
         submit 里再调一次 handleConfirm 会让「请输入当前登录密码」弹两次，所以这里只拦默认行为 -->
    <el-form
      :label-width="dialogFullscreen ? 'auto' : '96px'"
      :label-position="dialogFullscreen ? 'top' : 'right'"
      @submit.prevent
    >
      <el-form-item label="当前密码" required>
        <el-input
          v-model="password"
          type="password"
          show-password
          autocomplete="current-password"
          placeholder="当前登录账号的密码"
          @keyup.enter="handleConfirm"
        />
      </el-form-item>
      <!-- 开了两步验证时服务端还要验证码，防只拿到密码的人打开这些开关 -->
      <el-form-item v-if="twoFAEnabled" label="两步验证码" required>
        <el-input
          v-model="totpCode"
          maxlength="6"
          inputmode="numeric"
          autocomplete="one-time-code"
          placeholder="认证器里的 6 位数字"
          @keyup.enter="handleConfirm"
        />
      </el-form-item>
    </el-form>
    <template #footer>
      <el-button @click="visible = false">取消</el-button>
      <el-button
        type="primary"
        :loading="submitting || checking2FA"
        :disabled="submitting || checking2FA"
        @click="handleConfirm"
      >确认开启</el-button>
    </template>
  </el-dialog>
</template>

<style scoped lang="scss">
.verify-intro {
  display: flex;
  gap: 10px;
  margin-bottom: 18px;
  color: var(--el-text-color-primary);
  font-size: 14px;
  line-height: 1.6;
}

.verify-intro__icon {
  flex-shrink: 0;
  margin-top: 3px;
  color: var(--el-color-warning);
}

.verify-intro__hint {
  margin-top: 4px;
  color: var(--el-text-color-secondary);
  font-size: 12px;
}
</style>
