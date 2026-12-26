<template>
  <AppLayout>
    <SmartOpsPageHeader class="mb-5" :title="t('aiOpsAutoDispatch.title')" :description="t('aiOpsAutoDispatch.description')" />
    <main v-if="auth.isAdmin" class="mx-auto max-w-6xl space-y-5">
      <p v-if="error" role="alert" class="rounded border border-red-200 bg-red-50 p-3 text-sm text-red-700 dark:border-red-900 dark:bg-red-900/20 dark:text-red-300">{{ error }}</p>
      <section class="card space-y-4 p-5">
        <div class="grid gap-3 sm:grid-cols-[minmax(0,1fr)_auto] sm:items-end">
          <label class="text-sm">{{ t('aiOpsAutoDispatch.pool') }}
            <select v-model.number="selectedPolicyId" class="input mt-1 w-full" data-testid="dispatch-pool" @change="selectPool">
              <option :value="0">{{ t('aiOpsAutoDispatch.newPoolPrompt') }}</option>
              <option v-for="item in policies" :key="item.policy.id" :value="item.policy.id">{{ item.policy.name }} · {{ groupName(item.policy.group_id) }}</option>
            </select>
          </label>
          <button type="button" class="btn btn-secondary" data-testid="dispatch-new-pool" @click="newPool">{{ t('aiOpsAutoDispatch.newPool') }}</button>
        </div>
        <div class="grid gap-3 sm:grid-cols-[minmax(0,1fr)_auto] sm:items-end">
          <label class="text-sm">{{ t('aiOpsAutoDispatch.group') }}
            <select v-model.number="groupId" class="input mt-1 w-full" data-testid="dispatch-group" :disabled="Boolean(editing)" @change="changeGroup"><option :value="0">—</option><option v-for="group in groups" :key="group.id" :value="group.id">{{ group.name }}</option></select>
          </label>
          <p class="text-xs text-gray-500">{{ t('aiOpsAutoDispatch.modelIndependent') }}</p>
        </div>
        <p class="text-sm text-amber-700 dark:text-amber-300">{{ t('aiOpsAutoDispatch.scopeWarning') }}</p>
        <p v-if="!controlEnabled" class="text-sm text-amber-700 dark:text-amber-300">{{ t('aiOpsAutoDispatch.controlOff') }}</p>
      </section>

      <template v-if="groupId > 0">
        <section class="card space-y-4 p-5">
          <div class="flex flex-wrap items-center justify-between gap-3 border-b border-gray-100 pb-3 dark:border-dark-700">
            <h2 class="font-semibold">{{ t('aiOpsAutoDispatch.configuration') }}</h2>
            <label class="flex items-center gap-2 text-sm font-medium"><input v-model="enabled" type="checkbox" data-testid="dispatch-enabled" :disabled="(!controlEnabled || locked) && !enabled" />{{ t('aiOpsAutoDispatch.enabled') }}</label>
          </div>
          <p v-if="locked" class="text-sm text-amber-700 dark:text-amber-300">{{ t('aiOpsAutoDispatch.locked') }}</p>
          <div class="grid gap-4 md:grid-cols-2">
            <label class="text-sm">{{ t('aiOpsAutoDispatch.poolName') }}
              <input v-model.trim="poolName" class="input mt-1 w-full" maxlength="80" data-testid="dispatch-pool-name" :disabled="locked" />
            </label>
            <div class="text-sm">
              <label class="text-sm">{{ t('aiOpsAutoDispatch.primary') }}
                <input v-model="primarySearch" type="search" class="input mt-1 w-full" data-testid="dispatch-primary-search" :placeholder="t('aiOpsAutoDispatch.searchAccounts')" :disabled="locked" @input="onPrimarySearchInput" />
              </label>
              <p v-if="primarySearchState === 'debouncing' || primarySearchState === 'loading'" class="mt-1 text-xs text-primary-600" role="status" aria-live="polite">{{ t('aiOpsAutoDispatch.searchLoading') }}</p>
              <p v-else-if="primarySearchState === 'error'" class="mt-1 text-xs text-red-600" role="alert">{{ t('aiOpsAutoDispatch.searchFailed') }}</p>
              <p v-else-if="primarySearchState === 'done' && filteredPrimaryCandidates.length" class="mt-1 text-xs text-gray-500" role="status" aria-live="polite">{{ t('aiOpsAutoDispatch.searchResultCount', { count: filteredPrimaryCandidates.length }) }}</p>
              <p v-else-if="!primarySearch.trim()" class="mt-1 text-xs text-gray-500">{{ t('aiOpsAutoDispatch.searchNeedQuery') }}</p>
              <p v-if="primarySearchTruncated" class="mt-1 text-xs text-amber-700 dark:text-amber-300">{{ t('aiOpsAutoDispatch.searchTruncated') }}</p>
              <div class="mt-2 max-h-56 space-y-1 overflow-y-auto rounded border border-gray-200 p-2 dark:border-dark-700" role="listbox" :aria-label="t('aiOpsAutoDispatch.primary')">
                <button v-for="account in filteredPrimaryCandidates" :key="account.account_id" type="button" role="option" :aria-selected="primaryId === account.account_id" :data-testid="`dispatch-primary-option-${account.account_id}`" class="flex w-full items-center justify-between rounded px-2 py-2 text-left hover:bg-gray-50 dark:hover:bg-dark-700" :class="primaryId === account.account_id ? 'bg-primary-50 text-primary-700 dark:bg-primary-900/20 dark:text-primary-300' : ''" :disabled="locked" @click="primaryId = account.account_id">
                  <span class="min-w-0 truncate">{{ account.name }} #{{ account.account_id }}</span>
                  <span v-if="primaryId === account.account_id" class="ml-2 text-xs">{{ t('aiOpsAutoDispatch.selected') }}</span>
                </button>
                <p v-if="primarySearchState === 'done' && !filteredPrimaryCandidates.length" class="px-2 py-3 text-xs text-gray-500">{{ primarySearchCandidates.length ? t('aiOpsAutoDispatch.searchNoEligibleAccounts') : t('aiOpsAutoDispatch.noMatchingAccounts') }}</p>
              </div>
              <p class="mt-1 text-xs text-gray-500">{{ t('aiOpsAutoDispatch.selectedPrimary') }}: {{ primaryId ? accountName(primaryId) : '—' }}</p>
            </div>
            <div class="text-sm">
              <p class="mb-2">{{ t('aiOpsAutoDispatch.backups') }}</p>
              <input v-model="backupSearch" type="search" class="input mb-2 w-full" data-testid="dispatch-backup-search" :placeholder="t('aiOpsAutoDispatch.searchBackupAccounts')" :disabled="locked" @input="onBackupSearchInput" />
              <p v-if="!backupSearch.trim()" class="mb-2 text-xs text-gray-500">{{ t('aiOpsAutoDispatch.searchBackupHint') }}</p>
              <p v-if="backupSearchState === 'debouncing' || backupSearchState === 'loading'" class="mb-2 text-xs text-primary-600" role="status" aria-live="polite">{{ t('aiOpsAutoDispatch.searchLoading') }}</p>
              <p v-else-if="backupSearchState === 'error'" class="mb-2 text-xs text-red-600" role="alert">{{ t('aiOpsAutoDispatch.searchFailed') }}</p>
              <p v-else-if="backupSearchState === 'done' && filteredBackupCandidates.length" class="mb-2 text-xs text-gray-500" role="status" aria-live="polite">{{ t('aiOpsAutoDispatch.searchResultCount', { count: filteredBackupCandidates.length }) }}</p>
              <p v-if="backupSearchTruncated" class="mb-2 text-xs text-amber-700 dark:text-amber-300">{{ t('aiOpsAutoDispatch.searchTruncated') }}</p>
              <div v-if="backupSearch.trim()" class="mb-3 max-h-48 space-y-1 overflow-y-auto rounded border border-gray-200 p-2 dark:border-dark-700" role="listbox" :aria-label="t('aiOpsAutoDispatch.searchBackupAccounts')">
                <button v-for="account in filteredBackupCandidates" :key="account.account_id" type="button" role="option" :data-testid="`dispatch-backup-search-option-${account.account_id}`" class="flex w-full items-center justify-between rounded px-2 py-2 text-left hover:bg-gray-50 dark:hover:bg-dark-700" :disabled="locked" @click="addBackup(account.account_id)">
                  <span class="min-w-0 truncate">{{ account.name }} #{{ account.account_id }}</span>
                  <span class="ml-2 text-xs text-primary-600 dark:text-primary-300">{{ t('aiOpsAutoDispatch.addBackup') }}</span>
                </button>
                <p v-if="backupSearchState === 'done' && !filteredBackupCandidates.length" class="px-2 py-2 text-xs text-gray-500">{{ backupSearchCandidates.length ? t('aiOpsAutoDispatch.searchNoEligibleAccounts') : t('aiOpsAutoDispatch.noMatchingAccounts') }}</p>
              </div>
              <p class="mb-2 text-xs text-gray-500">{{ t('aiOpsAutoDispatch.backupSelectedCount', { count: backupIds.length }) }}</p>
              <div class="max-h-56 space-y-2 overflow-y-auto rounded border border-gray-200 p-3 dark:border-dark-700" data-testid="dispatch-backup-added-list">
                <div v-for="account in selectedBackupAccounts" :key="account.account_id" class="flex items-center gap-2">
                  <span class="min-w-0 flex-1 truncate">{{ account.name ? `${account.name} #${account.account_id}` : `#${account.account_id}` }}</span>
                  <button type="button" class="btn btn-secondary btn-sm" :aria-label="t('aiOpsAutoDispatch.removeBackup')" :title="t('aiOpsAutoDispatch.removeBackup')" :data-testid="`dispatch-backup-remove-${account.account_id}`" :disabled="locked" @click="removeBackup(account.account_id)">{{ t('aiOpsAutoDispatch.removeBackup') }}</button>
                  <button type="button" class="btn btn-secondary btn-sm" :aria-label="t('aiOpsAutoDispatch.moveUp')" :title="t('aiOpsAutoDispatch.moveUp')" :data-testid="`dispatch-backup-up-${account.account_id}`" :disabled="locked || backupIds.indexOf(account.account_id) <= 0" @click="moveBackup(account.account_id, -1)"><span class="i-lucide-arrow-up size-4" aria-hidden="true" /></button>
                  <button type="button" class="btn btn-secondary btn-sm" :aria-label="t('aiOpsAutoDispatch.moveDown')" :title="t('aiOpsAutoDispatch.moveDown')" :data-testid="`dispatch-backup-down-${account.account_id}`" :disabled="locked || backupIds.indexOf(account.account_id) < 0 || backupIds.indexOf(account.account_id) >= backupIds.length - 1" @click="moveBackup(account.account_id, 1)"><span class="i-lucide-arrow-down size-4" aria-hidden="true" /></button>
                </div>
                <p v-if="!backupIds.length" class="text-xs text-gray-500">{{ t('aiOpsAutoDispatch.noBackups') }}</p>
              </div>
            </div>
          </div>
          <div class="grid gap-3 sm:grid-cols-2 lg:grid-cols-3">
            <label class="text-sm">{{ t('aiOpsAutoDispatch.errorRate') }} (%)<input v-model.number="errorRatePercent" type="number" min="1" max="100" class="input mt-1 w-full" :disabled="locked" /></label>
            <label class="text-sm">{{ t('aiOpsAutoDispatch.window') }} (min)<input v-model.number="windowMinutes" type="number" min="1" max="60" class="input mt-1 w-full" :disabled="locked" /></label>
            <label class="text-sm">{{ t('aiOpsAutoDispatch.minSamples') }}<input v-model.number="minSamples" type="number" min="1" max="5000" class="input mt-1 w-full" :disabled="locked" /></label>
            <label class="text-sm">{{ t('aiOpsAutoDispatch.recoveryRate') }} (%)<input v-model.number="recoverySuccessPercent" type="number" min="1" max="100" class="input mt-1 w-full" :disabled="locked" /></label>
            <label class="text-sm">{{ t('aiOpsAutoDispatch.firstToken') }} P95 (ms)<input v-model.number="recoveryFirstTokenP95Ms" type="number" min="100" max="120000" class="input mt-1 w-full" :disabled="locked" /></label>
            <label class="text-sm">{{ t('aiOpsAutoDispatch.probeSamples') }}<input v-model.number="recoveryProbeCount" type="number" min="2" max="20" class="input mt-1 w-full" :disabled="locked" /></label>
            <label class="text-sm">{{ t('aiOpsAutoDispatch.probeInterval') }} (sec)<input v-model.number="probeIntervalSeconds" type="number" min="15" max="3600" class="input mt-1 w-full" :disabled="locked" /></label>
          </div>
          <section class="space-y-2 rounded border border-gray-200 p-3 dark:border-dark-700" aria-labelledby="dispatch-ignore-title">
            <div class="grid gap-2 sm:grid-cols-[minmax(0,1fr)_minmax(0,2fr)] sm:items-end">
              <label id="dispatch-ignore-title" class="text-sm">{{ t('aiOpsAutoDispatch.ignoreTemplate') }}
                <select v-model="ignoreTemplateId" class="input mt-1 w-full" data-testid="dispatch-ignore-template" @change="applyIgnoreTemplate">
                  <option v-for="item in ignoreTemplates" :key="item.id" :value="item.id">{{ ignoreTemplateLabel(item.id) }}</option>
                  <option value="custom">{{ t('aiOpsAutoDispatch.ignoreCustom') }}</option>
                </select>
              </label>
              <p class="text-xs text-gray-500">{{ t('aiOpsAutoDispatch.ignoreHint') }}</p>
            </div>
            <div class="grid gap-2 sm:grid-cols-2 lg:grid-cols-3">
              <label v-for="category in errorCategories" :key="category" class="flex items-center gap-2 text-xs">
                <input v-model="ignoredErrorCategories" type="checkbox" :value="category" data-testid="dispatch-ignore-category" @change="markIgnoreTemplateCustom" />
                <span>{{ errorCategoryLabel(category) }}</span>
              </label>
            </div>
          </section>
          <label class="flex items-start gap-2 text-sm"><input v-model="consent" type="checkbox" data-testid="dispatch-consent" class="mt-0.5" /><span>{{ t('aiOpsAutoDispatch.consent') }}</span></label>
          <div class="flex flex-wrap items-center gap-3">
            <button type="button" class="btn btn-primary" :disabled="saving || !consent || !valid || (locked && enabled)" data-testid="dispatch-save" @click="save">{{ t('aiOpsAutoDispatch.save') }}</button>
            <p v-if="saved" role="status" class="text-sm text-emerald-700 dark:text-emerald-300">{{ t('aiOpsAutoDispatch.saved') }}</p>
          </div>
        </section>

        <section v-for="item in scopePolicies" :key="item.policy.id" class="card space-y-4 p-5" data-testid="dispatch-status">
          <div class="flex flex-wrap items-center justify-between gap-3">
            <h2 class="font-semibold">{{ item.policy.name }} · {{ t('aiOpsAutoDispatch.liveStatus') }}</h2>
            <span class="rounded border px-2 py-1 text-xs">{{ stateText(item.state.status) }}</span>
          </div>
          <div class="grid gap-3 sm:grid-cols-2 lg:grid-cols-4">
            <div><p class="text-xs text-gray-500">{{ t('aiOpsAutoDispatch.currentAccount') }}</p><strong>{{ currentAccountName(item) }}</strong></div>
            <div><p class="text-xs text-gray-500">{{ t('aiOpsAutoDispatch.errorRate') }}</p><strong>{{ item.state.error_rate.toFixed(1) }}%</strong><p class="text-xs text-gray-500">{{ item.state.errors }} / {{ item.state.requests }} · {{ accountName(item.state.measured_account_id || item.policy.primary.account_id) }}</p><p class="text-xs text-gray-500">{{ t('aiOpsAutoDispatch.errorRateScope') }}</p></div>
            <div><p class="text-xs text-gray-500">{{ t('aiOpsAutoDispatch.recoveryRate') }}</p><strong>{{ item.state.recent_probe_success_rate.toFixed(1) }}%</strong><p class="text-xs text-gray-500">{{ item.state.recent_probe_success }} / {{ item.state.recent_probe_count }}</p></div>
            <div><p class="text-xs text-gray-500">{{ t('aiOpsAutoDispatch.firstToken') }} P95 (ms)</p><strong>{{ item.state.first_token_p95_ms ?? '—' }}</strong></div>
          </div>
          <p class="text-xs text-gray-500">{{ t('aiOpsAutoDispatch.observed') }} {{ formatTime(item.state.observed_at) }} · {{ t('aiOpsAutoDispatch.lastProbe') }} {{ formatTime(item.state.last_probe_at) }} · {{ t('aiOpsAutoDispatch.nextProbe') }} {{ formatTime(item.state.next_probe_at) }}</p>
          <div class="overflow-x-auto">
            <table class="w-full text-left text-xs">
              <thead><tr class="border-b border-gray-100 dark:border-dark-700"><th class="py-2">{{ t('aiOpsAutoDispatch.time') }}</th><th>{{ t('aiOpsAutoDispatch.event') }}</th><th>{{ t('aiOpsAutoDispatch.account') }}</th><th>{{ t('aiOpsAutoDispatch.detail') }}</th></tr></thead>
              <tbody><tr v-for="(event, index) in [...item.state.history].reverse()" :key="`${event.at}:${index}`" class="border-b border-gray-100 dark:border-dark-700"><td class="py-2">{{ formatTime(event.at) }}</td><td>{{ eventText(event.kind) }}</td><td>{{ event.account_id ? accountName(event.account_id) : '—' }}</td><td>{{ event.detail }}<span v-if="event.requests"> · {{ event.errors }}/{{ event.requests }} ({{ (event.error_rate ?? 0).toFixed(1) }}%)</span></td></tr><tr v-if="!item.state.history.length"><td colspan="4" class="py-3 text-gray-500">{{ t('aiOpsAutoDispatch.noEvents') }}</td></tr></tbody>
            </table>
          </div>
          <details>
            <summary class="cursor-pointer text-sm font-medium">{{ t('aiOpsAutoDispatch.probes') }}</summary>
            <div class="mt-2 overflow-x-auto"><table class="w-full text-left text-xs"><tbody><tr v-for="probe in item.probes" :key="probe.id" class="border-t border-gray-100 dark:border-dark-700"><td class="py-2">{{ formatTime(probe.created_at) }}</td><td>{{ accountName(probe.account_id) }}</td><td>{{ probe.status }}</td><td>{{ probe.first_token_ms ?? '—' }} ms</td></tr><tr v-if="!item.probes.length"><td class="py-2 text-gray-500">{{ t('aiOpsAutoDispatch.noProbes') }}</td></tr></tbody></table></div>
          </details>
        </section>
      </template>
    </main>
    <p v-else role="alert">{{ t('aiOpsAutoDispatch.unavailable') }}</p>
  </AppLayout>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import AppLayout from '@/components/layout/AppLayout.vue'
import SmartOpsPageHeader from '@/components/admin/operations/SmartOpsPageHeader.vue'
import { useAuthStore } from '@/stores/auth'
import { getAll } from '@/api/admin/groups'
import type { FoundationCandidate } from '@/api/admin/aiOpsFoundation'
import { aiOpsAutoDispatchAPI, type AutoDispatchPolicy, type AutoDispatchSnapshot } from '@/api/admin/aiOpsAutoDispatch'

const { t, te, locale } = useI18n()
const auth = useAuthStore()
const groups = ref<{ id: number; name: string }[]>([])
const groupId = ref(0)
// Retained only when editing a legacy pool; new pools do not select a model.
const model = ref('')
const policies = ref<AutoDispatchSnapshot[]>([])
const selectedPolicyId = ref(0)
const poolName = ref('')
const errorCategories = ref<string[]>([])
const ignoreTemplates = ref<{ id: string; categories: string[] }[]>([])
const ignoreTemplateId = ref('none')
const ignoredErrorCategories = ref<string[]>([])
const controlEnabled = ref(false)
const saving = ref(false)
const saved = ref(false)
const consent = ref(false)
const error = ref('')
const enabled = ref(false)
const primaryId = ref(0)
const backupIds = ref<number[]>([])
const primarySearch = ref('')
const backupSearch = ref('')
const searchedCandidates = ref<FoundationCandidate[]>([])
const primarySearchCandidates = ref<FoundationCandidate[]>([])
const backupSearchCandidates = ref<FoundationCandidate[]>([])
type SearchState = 'idle' | 'debouncing' | 'loading' | 'done' | 'error'
const primarySearchState = ref<SearchState>('idle')
const backupSearchState = ref<SearchState>('idle')
const primarySearchTruncated = ref(false)
const backupSearchTruncated = ref(false)
const errorRatePercent = ref(30)
const windowMinutes = ref(5)
const minSamples = ref(10)
const recoverySuccessPercent = ref(90)
const recoveryFirstTokenP95Ms = ref(15000)
const recoveryProbeCount = ref(5)
const probeIntervalSeconds = ref(60)
const editing = ref<AutoDispatchPolicy | null>(null)
let alive = true
let controller: AbortController | undefined
let pollTimer: ReturnType<typeof setInterval> | undefined
const searchTimers: Record<'primary' | 'backup', ReturnType<typeof setTimeout> | undefined> = { primary: undefined, backup: undefined }
const searchControllers: Record<'primary' | 'backup', AbortController | undefined> = { primary: undefined, backup: undefined }
const scopePolicies = computed(() => policies.value.filter(item => item.policy.group_id === groupId.value))
const currentState = computed(() => policies.value.find(item => item.policy.id === selectedPolicyId.value)?.state)
const locked = computed(() => Boolean(currentState.value?.failover_at))
const candidatePool = computed(() => searchedCandidates.value.filter(item => item.group_ids.includes(groupId.value)))
const primaryCandidates = computed(() => candidatePool.value.filter(item => (item.config_eligible || item.account_id === editing.value?.primary.account_id) && item.platform === 'openai' && item.type === 'apikey' && item.group_ids.length === 1))
const backupCandidates = computed(() => candidatePool.value.filter(item => (item.backup_eligible || editing.value?.backups.some(account => account.account_id === item.account_id)) && item.platform === 'openai' && item.type === 'apikey' && item.group_ids.length === 1))
function rememberCandidates(items: FoundationCandidate[]) {
  const byID = new Map<number, FoundationCandidate>()
  for (const candidate of searchedCandidates.value) byID.set(candidate.account_id, candidate)
  for (const candidate of items) byID.set(candidate.account_id, candidate)
  searchedCandidates.value = [...byID.values()]
}
function stopAccountSearch(lane: 'primary' | 'backup') {
  if (searchTimers[lane]) clearTimeout(searchTimers[lane])
  searchTimers[lane] = undefined
  searchControllers[lane]?.abort()
  searchControllers[lane] = undefined
}
function clearSearchLane(lane: 'primary' | 'backup') {
  stopAccountSearch(lane)
  if (lane === 'primary') {
    primarySearchCandidates.value = []
    primarySearchState.value = 'idle'
    primarySearchTruncated.value = false
  } else {
    backupSearchCandidates.value = []
    backupSearchState.value = 'idle'
    backupSearchTruncated.value = false
  }
}
function runAccountSearch(lane: 'primary' | 'backup', raw: string) {
  stopAccountSearch(lane)
  const query = raw.trim()
  const setState = lane === 'primary' ? (value: SearchState) => { primarySearchState.value = value } : (value: SearchState) => { backupSearchState.value = value }
  const setTruncated = lane === 'primary' ? (value: boolean) => { primarySearchTruncated.value = value } : (value: boolean) => { backupSearchTruncated.value = value }
  const setResults = lane === 'primary' ? (items: FoundationCandidate[]) => { primarySearchCandidates.value = items } : (items: FoundationCandidate[]) => { backupSearchCandidates.value = items }
  setResults([])
  setTruncated(false)
  if (!groupId.value || !query) {
    setState('idle')
    return
  }
  const request = new AbortController()
  searchControllers[lane] = request
  setState('debouncing')
  searchTimers[lane] = setTimeout(async () => {
    if (request.signal.aborted) return
    setState('loading')
    try {
      const result = await aiOpsAutoDispatchAPI.searchCandidates(groupId.value, query, request.signal)
      if (!alive || request.signal.aborted) return
      rememberCandidates(result.candidates)
      setResults(result.candidates)
      setTruncated(result.truncated)
      setState('done')
    } catch {
      if (!alive || request.signal.aborted) return
      setResults([])
      setState('error')
    }
  }, 180)
}
function onPrimarySearchInput(event: Event) {
  const value = (event.currentTarget as HTMLInputElement).value
  primarySearch.value = value
  runAccountSearch('primary', value)
}
function onBackupSearchInput(event: Event) {
  const value = (event.currentTarget as HTMLInputElement).value
  backupSearch.value = value
  runAccountSearch('backup', value)
}
const filteredPrimaryCandidates = computed(() => primarySearchCandidates.value.filter(item => (item.config_eligible || item.account_id === editing.value?.primary.account_id) && item.platform === 'openai' && item.type === 'apikey' && item.group_ids.length === 1))
const availableBackupCandidates = computed(() => backupSearchCandidates.value.filter(item => (item.backup_eligible || editing.value?.backups.some(account => account.account_id === item.account_id)) && item.platform === 'openai' && item.type === 'apikey' && item.group_ids.length === 1 && item.account_id !== primaryId.value && !backupIds.value.includes(item.account_id)))
const filteredBackupCandidates = computed(() => availableBackupCandidates.value)
const selectedBackupAccounts = computed(() => backupIds.value.map(id => ({ account_id: id, name: candidatePool.value.find(account => account.account_id === id)?.name ?? '' })))
const valid = computed(() => {
  if (!poolName.value.trim() || poolName.value.length > 80 || !groupId.value || (enabled.value && (!primaryId.value || backupIds.value.length === 0))) return false
  if (enabled.value && !primaryCandidates.value.some(account => account.account_id === primaryId.value) && primaryId.value !== editing.value?.primary.account_id) return false
  return backupIds.value.every(id => (backupCandidates.value.some(account => account.account_id === id) || id === editing.value?.backups.find(item => item.account_id === id)?.account_id) && id !== primaryId.value)
})

function formatTime(value?: string): string {
  if (!value) return '—'
  const date = new Date(value)
  return Number.isNaN(date.getTime()) ? '—' : date.toLocaleString(locale.value, { timeZoneName: 'short' })
}
function stateText(value: string): string { const key = `aiOpsAutoDispatch.states.${value}`; return te(key) ? t(key) : value }
function eventText(value: string): string { const key = `aiOpsAutoDispatch.events.${value}`; return te(key) ? t(key) : value }
function accountName(id: number): string {
  const item = candidatePool.value.find(candidate => candidate.account_id === id)
  return item ? `${item.name} #${id}` : `#${id}`
}
function groupName(id: number): string { return groups.value.find(item => item.id === id)?.name ?? `#${id}` }
function errorCategoryLabel(category: string): string {
  const key = `channelMonitorV2.errorCategories.${category}`
  return te(key) ? t(key) : category
}
function ignoreTemplateLabel(id: string): string {
  if (id === 'none') return t('aiOpsAutoDispatch.ignoreNone')
  if (id === 'channel_monitor_v2_default') return t('aiOpsAutoDispatch.ignoreMonitorDefault')
  return id
}
function applyIgnoreTemplate() {
  const template = ignoreTemplates.value.find(item => item.id === ignoreTemplateId.value)
  if (template) ignoredErrorCategories.value = [...template.categories]
}
function markIgnoreTemplateCustom() {
  const current = new Set(ignoredErrorCategories.value)
  const template = ignoreTemplates.value.find(item => item.id !== 'none' && item.categories.length === current.size && item.categories.every(category => current.has(category)))
  ignoreTemplateId.value = template?.id ?? (current.size === 0 ? 'none' : 'custom')
}
function currentAccountName(item: AutoDispatchSnapshot): string {
  if (item.state.status === 'backup_exhausted') return t('aiOpsAutoDispatch.noActiveAccount')
  return accountName(item.state.active_backup_id || item.policy.primary.account_id)
}
function applyPolicy(item?: AutoDispatchSnapshot) {
  editing.value = item?.policy ?? null
  poolName.value = item?.policy.name ?? ''
  enabled.value = item?.policy.mode === 'automatic'
  primaryId.value = item?.policy.primary.account_id ?? 0
  backupIds.value = item?.policy.backups.map(account => account.account_id) ?? []
  errorRatePercent.value = item?.policy.error_rate_percent ?? 30
  windowMinutes.value = item?.policy.window_minutes ?? 5
  minSamples.value = item?.policy.min_samples ?? 10
  recoverySuccessPercent.value = item?.policy.recovery_success_percent ?? 90
  recoveryFirstTokenP95Ms.value = item?.policy.recovery_first_token_p95_ms ?? 15000
  recoveryProbeCount.value = item?.policy.recovery_probe_count ?? 5
  probeIntervalSeconds.value = item?.policy.probe_interval_seconds ?? 60
  ignoredErrorCategories.value = [...(item?.policy.ignored_error_categories ?? [])]
  markIgnoreTemplateCustom()
}
function moveBackup(id: number, direction: -1 | 1) {
  const index = backupIds.value.indexOf(id)
  const target = index + direction
  if (index < 0 || target < 0 || target >= backupIds.value.length) return
  const next = [...backupIds.value]
  const selected = next[index]
  next[index] = next[target]
  next[target] = selected
  backupIds.value = next
}
function addBackup(id: number) {
  if (locked.value || id === primaryId.value || backupIds.value.includes(id)) return
  backupIds.value = [...backupIds.value, id]
  backupSearch.value = ''
  clearSearchLane('backup')
}
function removeBackup(id: number) {
  if (locked.value) return
  backupIds.value = backupIds.value.filter(item => item !== id)
}
async function loadMeta(signal: AbortSignal) {
  const result = await aiOpsAutoDispatchAPI.list(signal)
  if (!alive || signal.aborted) return
  policies.value = result.items
  controlEnabled.value = result.control_enabled
  errorCategories.value = result.error_categories
  ignoreTemplates.value = result.error_ignore_templates
  if (!ignoreTemplates.value.some(item => item.id === ignoreTemplateId.value)) ignoreTemplateId.value = 'none'
}
async function pollStatus() {
  if (!alive) return
  try {
    const result = await aiOpsAutoDispatchAPI.list()
    if (alive) {
      policies.value = result.items
      controlEnabled.value = result.control_enabled
    }
  } catch {
    if (alive) error.value = t('aiOpsAutoDispatch.loadFailed')
  }
}
function resetSearches() {
  clearSearchLane('primary')
  clearSearchLane('backup')
  primarySearch.value = ''
  backupSearch.value = ''
  searchedCandidates.value = []
}
function changeGroup() {
  resetSearches()
  primaryId.value = 0
  backupIds.value = []
  saved.value = false
}
function newPool() {
  selectedPolicyId.value = 0
  model.value = ''
  resetSearches()
  applyPolicy()
  consent.value = false
  saved.value = false
  error.value = ''
}
async function selectPool() {
  const selected = policies.value.find(item => item.policy.id === selectedPolicyId.value)
  if (!selected) {
    newPool()
    return
  }
  groupId.value = selected.policy.group_id
  model.value = selected.policy.model
  resetSearches()
  applyPolicy(selected)
}
async function save() {
  if (!valid.value || !consent.value || locked.value) return
  const old = editing.value
  const policy: AutoDispatchPolicy = {
    id: old?.id ?? 0,
    revision: old?.revision ?? 0,
    name: poolName.value.trim(),
    group_id: groupId.value,
    model: model.value,
    mode: enabled.value ? 'automatic' : 'disabled',
    primary: { account_id: primaryId.value, revision: locked.value ? old?.primary.revision ?? -1 : candidatePool.value.find(item => item.account_id === primaryId.value)?.revision ?? old?.primary.revision ?? -1 },
    backups: backupIds.value.map(id => ({ account_id: id, revision: locked.value ? old?.backups.find(item => item.account_id === id)?.revision ?? -1 : candidatePool.value.find(item => item.account_id === id)?.revision ?? old?.backups.find(item => item.account_id === id)?.revision ?? -1 })),
    error_rate_percent: errorRatePercent.value,
    window_minutes: windowMinutes.value,
    min_samples: minSamples.value,
    recovery_success_percent: recoverySuccessPercent.value,
    recovery_first_token_p95_ms: recoveryFirstTokenP95Ms.value,
    recovery_probe_count: recoveryProbeCount.value,
    probe_interval_seconds: probeIntervalSeconds.value,
    ignored_error_categories: [...ignoredErrorCategories.value],
  }
  saving.value = true
  consent.value = false
  error.value = ''
  try {
    const result = await aiOpsAutoDispatchAPI.save(policy)
    if (!alive) return
    selectedPolicyId.value = result.id
    editing.value = result
    model.value = result.model
    await loadMeta(new AbortController().signal)
    saved.value = true
  } catch {
    if (alive) error.value = t('aiOpsAutoDispatch.saveFailed')
  } finally {
    if (alive) saving.value = false
  }
}
onMounted(async () => {
  if (!auth.isAdmin) return
  pollTimer = setInterval(() => { void pollStatus() }, 15000)
  controller = new AbortController()
  try {
    const [list] = await Promise.all([getAll(undefined, controller.signal), loadMeta(controller.signal)])
    if (alive && !controller.signal.aborted) groups.value = list
  } catch {
    if (alive) error.value = t('aiOpsAutoDispatch.loadFailed')
  }
})
onBeforeUnmount(() => { alive = false; controller?.abort(); clearSearchLane('primary'); clearSearchLane('backup'); if (pollTimer) clearInterval(pollTimer) })
</script>
