<script setup lang="ts">
import { computed } from 'vue'

// 日志「按账号过滤」条（v4.0.6 issue #191 起在任务页日志弹窗，v4.1.4 issue #211 起历史日志共用）。
// conc 输出每行带 `[变量名#序号] ` 前缀，出现 ≥2 个不同序号才显示；desi / 普通日志没有前缀，自然不出现。
// 只负责选，不碰日志内容：复制 / 下载仍是完整日志，由各页面自己保证。
const props = defineProps<{
  tags: number[]
  /** 选中的账号序号，null = 全部 */
  modelValue: number | null
}>()

const emit = defineEmits<{
  'update:modelValue': [value: number | null]
}>()

// 选中的序号暂时不在了（正文刚被清空、重拉）时页面会按「全部」显示，高亮也要跟着落到「全部」
const activeTag = computed(() => (
  props.modelValue !== null && props.tags.includes(props.modelValue) ? props.modelValue : null
))

function select(tag: number | null) {
  // 和传入的原始值比，而不是和 activeTag 比：序号暂时不在时用户点「全部」也要真的清掉选择，
  // 否则那个序号一回来又会被过滤
  if (props.modelValue === tag) return
  emit('update:modelValue', tag)
}
</script>

<template>
  <div v-if="tags.length >= 2" class="viewer-account-filter" role="group" aria-label="按账号过滤日志">
    <span class="viewer-account-filter-label">账号</span>
    <button
      type="button"
      class="viewer-account-chip"
      :class="{ 'viewer-account-chip--active': activeTag === null }"
      :aria-pressed="activeTag === null"
      @click="select(null)"
    >全部</button>
    <button
      v-for="tag in tags"
      :key="tag"
      type="button"
      class="viewer-account-chip"
      :class="{ 'viewer-account-chip--active': activeTag === tag }"
      :aria-pressed="activeTag === tag"
      @click="select(tag)"
    >#{{ tag }}</button>
  </div>
</template>

<style scoped lang="scss">
// 夹在头部分隔线与日志区之间，底色、边线与日志弹窗底部状态栏同一套。
// 桌面按钮换行排，最多两行高，再多就在条内纵向滚动，不会把日志区挤没；移动端见下方媒体查询改成单行横滑。
// --viewer-border-soft 由任务页日志弹窗提供，其它弹窗没有这个变量，走回退色。
.viewer-account-filter {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 6px;
  max-height: 66px;
  overflow-y: auto;
  padding: 7px 22px;
  border-bottom: 1px solid var(--viewer-border-soft, var(--el-border-color-light));
  background: color-mix(in srgb, var(--el-fill-color-lighter) 60%, transparent);
  flex-shrink: 0;
}

.viewer-account-filter-label {
  flex-shrink: 0;
  margin-right: 2px;
  font-size: 12px;
  color: var(--dd-text-3);
}

// 外观照日志弹窗头部的 .tool-btn 缩一档：同样的边线、悬停与选中配色，高度 24px
.viewer-account-chip {
  flex-shrink: 0;
  height: 24px;
  padding: 0 9px;
  border: 1px solid var(--viewer-border-soft, var(--el-border-color-light));
  background: var(--dd-surface-solid);
  color: var(--el-text-color-regular);
  // 按钮角色：桌面 = control 档，≤768 自动换成移动端刻度
  border-radius: var(--dd-radius-button);
  font-size: 12px;
  font-family: var(--dd-font-mono);
  white-space: nowrap;
  cursor: pointer;
  transition:
    color var(--dd-motion-fast) var(--dd-ease-standard),
    background-color var(--dd-motion-fast) var(--dd-ease-standard),
    border-color var(--dd-motion-fast) var(--dd-ease-standard);

  &:hover:not(.viewer-account-chip--active) {
    color: var(--dd-accent-ink);
    border-color: color-mix(in srgb, var(--dd-accent) 40%, var(--el-border-color-light));
    background: color-mix(in srgb, var(--dd-accent) 6%, transparent);
  }

  &--active {
    background: color-mix(in srgb, var(--dd-accent) 10%, transparent);
    color: var(--dd-accent-ink);
    border-color: color-mix(in srgb, var(--dd-accent) 40%, transparent);
    font-weight: 600;
  }

  &:focus-visible {
    outline: 2px solid color-mix(in srgb, var(--dd-accent) 60%, transparent);
    outline-offset: 1px;
  }
}

@media (max-width: 768px) {
  // 移动端过滤条改成单行横滑：20 个账号换行会占掉好几行日志区。
  // 隐藏滚动条、overscroll-behavior-x 用 auto，与全局 .dd-scroll-row 同一口径（不加 -webkit-overflow-scrolling）。
  .viewer-account-filter {
    flex-wrap: nowrap;
    max-height: none;
    overflow-x: auto;
    overflow-y: hidden;
    overscroll-behavior-x: auto;
    scrollbar-width: none;
    padding: 6px 14px;

    &::-webkit-scrollbar {
      display: none;
    }
  }

  .viewer-account-chip {
    height: 28px;
    padding: 0 11px;
  }
}
</style>
