import { onActivated, onBeforeUnmount, onDeactivated, onMounted, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { useScriptWorkspaceActions } from './useScriptWorkspaceActions'
import { useScriptWorkspaceBrowser } from './useScriptWorkspaceBrowser'

export function useScriptWorkspace() {
  const router = useRouter()
  const route = useRoute()

  const browser = useScriptWorkspaceBrowser()
  const actions = useScriptWorkspaceActions({
    selectedFile: browser.selectedFile,
    fileContent: browser.fileContent,
    originalContent: browser.originalContent,
    isBinary: browser.isBinary,
    isEditing: browser.isEditing,
    hasChanges: browser.hasChanges,
    loadTree: browser.loadTree,
    loadFileContent: browser.loadFileContent,
    extractScriptErrorMessage: browser.extractScriptErrorMessage,
    openFile: browser.openFile,
    triggerEditorAutoFocus: browser.triggerEditorAutoFocus
  })
  let skipInitialActivated = true

  onMounted(() => {
    window.addEventListener('keydown', actions.handleKeyDown)
    void browser.loadTree()
  })

  onActivated(() => {
    // 脚本页被 keep-alive 缓存：Ctrl+S 监听必须跟着激活 / 失活挂摘，
    // 否则离开脚本页后在任何页面按 Ctrl+S 都会保存脚本（v4.0.6，issue #191 同一个坑）。
    // 同一个函数重复 addEventListener 是空操作，与 onMounted 那次叠加不会挂两份；
    // 放在下面「跳过首次」判断之前，首次激活也照挂。
    window.addEventListener('keydown', actions.handleKeyDown)
    if (skipInitialActivated) {
      skipInitialActivated = false
      return
    }
    void browser.loadTree()
  })

  async function openFileFromRoute(fileParam?: string) {
    if (!fileParam) return

    await browser.openFile(fileParam)
    await router.replace({ path: '/scripts' })
  }

  watch(
    () => route.query.file,
    (fileParam) => {
      if (typeof fileParam !== 'string' || !fileParam.trim()) {
        return
      }
      void openFileFromRoute(fileParam)
    },
    { immediate: true }
  )

  watch(
    () => route.query.upload,
    (uploadParam) => {
      if (uploadParam !== '1') {
        return
      }
      actions.openUploadDialog()
      void router.replace({ path: '/scripts' })
    },
    { immediate: true }
  )

  // 失活（切到别的页面、页面进了缓存）就摘掉，回来时由 onActivated 重新挂
  onDeactivated(() => {
    window.removeEventListener('keydown', actions.handleKeyDown)
  })

  onBeforeUnmount(() => {
    window.removeEventListener('keydown', actions.handleKeyDown)
  })

  return {
    ...browser,
    ...actions
  }
}
