import { computed, watch, type Ref } from 'vue'
import { useI18n } from 'vue-i18n'
import { getModelReasoning } from '@/api/admin/accounts'
import { PELICAN_EFFORTS } from '@/utils/intelligenceTest'

const labels: Record<string, string> = {
  none: 'None', minimal: 'Minimal', low: 'Low', medium: 'Medium',
  high: 'High', xhigh: 'XHigh', max: 'Max', ultra: 'Ultra'
}

// The server resolves account aliases and passthrough before looking up capabilities.
export function useAccountTestReasoning(
  accountId: () => number | null | undefined,
  modelId: () => string,
  effort: Ref<string>,
  mode: 'manual' | 'scheduled'
) {
  const { t } = useI18n()
  // Model discovery selects a default, not the set of selectable levels.
  const reasoningLevels = computed(() => mode === 'scheduled' && effort.value && !PELICAN_EFFORTS.includes(effort.value)
    ? [...PELICAN_EFFORTS, effort.value]
    : PELICAN_EFFORTS)
  const reasoningOptions = computed(() => reasoningLevels.value.map(value => ({
    value,
    label: labels[value] ? t(`admin.accounts.pelicanTest.reasoning${labels[value]}`) : value
  })))

  watch([accountId, () => modelId().trim()], ([id, model], previous, onCleanup) => {
    if (!id || !model) return
    let stale = false
    const scheduled = mode === 'scheduled'
    const load = async () => {
      try {
        const result = await getModelReasoning(id, model)
        if (stale || (scheduled && effort.value)) return
        if (reasoningLevels.value.includes(result.default_reasoning_level)) effort.value = result.default_reasoning_level
      } catch {
        if (stale) return
        // A temporary discovery failure must not overwrite a saved plan.
        if (!scheduled && !reasoningLevels.value.includes(effort.value)) effort.value = 'medium'
      }
    }
    // Scheduled forms use free-text model fields. Ignore stale responses even on failure.
    const timer = scheduled && previous[1] ? setTimeout(load, 200) : undefined
    onCleanup(() => { stale = true; clearTimeout(timer) })
    if (timer === undefined) void load()
  }, { immediate: true })

  return { reasoningLevels, reasoningOptions }
}
