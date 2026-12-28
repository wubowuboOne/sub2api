import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import AIOpsAutoDispatchView from '../AIOpsAutoDispatchView.vue'
import type { FoundationCandidate } from '@/api/admin/aiOpsFoundation'
import { aiOpsAutoDispatchAPI, type AutoDispatchPolicy, type AutoDispatchSnapshot } from '@/api/admin/aiOpsAutoDispatch'

vi.mock('@/stores/auth', () => ({ useAuthStore: () => ({ isAdmin: true }) }))
vi.mock('@/components/layout/AppLayout.vue', () => ({ default: { template: '<main><slot /></main>' } }))
vi.mock('@/components/admin/operations/SmartOpsPageHeader.vue', () => ({ default: { props: ['title', 'description'], template: '<header><h1>{{ title }}</h1><p>{{ description }}</p></header>' } }))
vi.mock('vue-i18n', async () => ({ ...await vi.importActual<typeof import('vue-i18n')>('vue-i18n'), useI18n: () => ({ t: (key: string, params?: Record<string, unknown>) => params ? `${key} ${Object.values(params).join(' ')}` : key, te: (key: string) => key.startsWith('channelMonitorV2.errorCategories') || key.startsWith('aiOpsAutoDispatch.states.'), locale: { value: 'en' } }) }))
vi.mock('@/api/admin/aiOpsAutoDispatch', () => ({ aiOpsAutoDispatchAPI: { list: vi.fn(), save: vi.fn(), searchCandidates: vi.fn() } }))

const categories = ['content_policy', 'authentication', 'context_limit', 'invalid_request', 'model_unsupported', 'group_access', 'quota_or_balance', 'account_pool_unavailable', 'rate_or_capacity', 'timeout', 'transport_or_stream', 'upstream_forbidden', 'not_found', 'client_cancelled', 'upstream_5xx', 'internal', 'other']
const ignored = ['authentication', 'client_cancelled', 'content_policy', 'context_limit', 'group_access', 'model_unsupported', 'not_found', 'quota_or_balance']
const policy = (id: number, name: string): AutoDispatchPolicy => ({
  id, revision: 1, name, group_id: 7, model: 'gpt-test', mode: 'disabled',
  primary: { account_id: 0, revision: 0 }, backups: [], error_rate_percent: 30, window_minutes: 5,
  min_samples: 10, recovery_success_percent: 90, recovery_first_token_p95_ms: 15000,
  recovery_probe_count: 5, probe_interval_seconds: 60, ignored_error_categories: [],
})
const snapshot = (value: AutoDispatchPolicy): AutoDispatchSnapshot => ({
  policy: value,
  state: { status: 'disabled', requests: 0, errors: 0, error_rate: 0, recent_probe_count: 0, recent_probe_success: 0, recent_probe_success_rate: 0, history: [] },
  probes: [],
})
const candidates: FoundationCandidate[] = [
  { account_id: 1, name: 'Primary', platform: 'openai', type: 'apikey', revision: 1, schedulable: true, model_supported: true, config_eligible: true, backup_eligible: false, reasons: [], group_ids: [7] },
  { account_id: 2, name: 'Backup', platform: 'openai', type: 'apikey', revision: 1, schedulable: false, model_supported: true, config_eligible: false, backup_eligible: true, reasons: [], group_ids: [7, 8] },
  { account_id: 3, name: 'Backup C', platform: 'openai', type: 'apikey', revision: 1, schedulable: false, model_supported: true, config_eligible: false, backup_eligible: true, reasons: [], group_ids: [7] },
  { account_id: 4, name: 'Shared-group Primary', platform: 'openai', type: 'apikey', revision: 1, schedulable: true, model_supported: true, config_eligible: true, backup_eligible: false, reasons: [], group_ids: [7, 8] },
  { account_id: 5, name: 'Unrestricted OAuth', platform: 'anthropic', type: 'oauth', revision: 1, schedulable: false, model_supported: false, config_eligible: false, backup_eligible: false, reasons: ['account_not_active'], group_ids: [] },
  { account_id: 6, name: 'Quality failed', platform: 'openai', type: 'apikey', revision: 1, schedulable: false, model_supported: true, config_eligible: false, backup_eligible: false, quality_blocked: true, reasons: ['scheduling_off', 'quality_scheduling_blocked'], group_ids: [] },
]

async function settleSearch() {
  await new Promise(resolve => setTimeout(resolve, 210))
  await flushPromises()
}

describe('AIOpsAutoDispatchView pool configuration', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    vi.mocked(aiOpsAutoDispatchAPI.list).mockResolvedValue({
      items: [snapshot(policy(1, 'Pool one')), snapshot(policy(2, 'Pool two'))], control_enabled: true,
      error_categories: categories, error_ignore_templates: [{ id: 'none', categories: [] }, { id: 'channel_monitor_v2_default', categories: ignored }],
    })
    vi.mocked(aiOpsAutoDispatchAPI.save).mockImplementation(async value => ({ ...value, id: 3, revision: 1 }))
    vi.mocked(aiOpsAutoDispatchAPI.searchCandidates).mockImplementation(async (query) => ({
      candidates: candidates.filter(item => `${item.name} ${item.account_id}`.toLowerCase().includes(query.toLowerCase())),
      truncated: false,
    }))
  })

  it('shows and focuses the new pool form even when automatic writes are disabled', async () => {
    vi.mocked(aiOpsAutoDispatchAPI.list).mockResolvedValue({
      items: [], control_enabled: false,
      error_categories: categories, error_ignore_templates: [{ id: 'none', categories: [] }],
    })
    const wrapper = mount(AIOpsAutoDispatchView, { attachTo: document.body })
    try {
      await flushPromises()
      await wrapper.get('[data-testid="dispatch-new-pool"]').trigger('click')
      const name = wrapper.get('[data-testid="dispatch-pool-name"]')
      expect(name.isVisible()).toBe(true)
      expect(document.activeElement).toBe(name.element)
      expect(wrapper.get('[data-testid="dispatch-enabled"]').attributes('disabled')).toBeDefined()
      expect(aiOpsAutoDispatchAPI.save).not.toHaveBeenCalled()
    } finally {
      wrapper.unmount()
    }
  })

  it('searches the backend on input, shows search status, and creates a pool without a model', async () => {
    const wrapper = mount(AIOpsAutoDispatchView, { global: { stubs: { Teleport: true } } })
    await flushPromises()
    expect(wrapper.get('[data-testid="dispatch-pool"]').text()).toContain('Pool one')
    expect(wrapper.get('[data-testid="dispatch-pool"]').text()).toContain('Pool two')

    await wrapper.get('[data-testid="dispatch-new-pool"]').trigger('click')
    expect(wrapper.find('[data-testid="dispatch-model"]').exists()).toBe(false)
    await wrapper.get('[data-testid="dispatch-pool-name"]').setValue('Pool three')
    await wrapper.get('[data-testid="dispatch-primary-search"]').setValue('Primary')
    expect(wrapper.get('[data-testid="dispatch-primary-search"]').element).toBeTruthy()
    expect(wrapper.text()).toContain('aiOpsAutoDispatch.searchLoading')
    await settleSearch()
    expect(aiOpsAutoDispatchAPI.searchCandidates).toHaveBeenCalledWith('Primary', expect.any(AbortSignal))
    expect(wrapper.text()).toContain('aiOpsAutoDispatch.searchResultCount')
    expect(wrapper.find('[data-testid="dispatch-primary-option-1"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="dispatch-primary-option-2"]').exists()).toBe(false)
    await wrapper.get('[data-testid="dispatch-primary-search"]').setValue('Shared-group')
    await settleSearch()
    expect(wrapper.find('[data-testid="dispatch-primary-option-4"]').exists()).toBe(true)
    await wrapper.get('[data-testid="dispatch-primary-search"]').setValue('Unrestricted')
    await settleSearch()
    expect(wrapper.find('[data-testid="dispatch-primary-option-5"]').exists()).toBe(true)
    await wrapper.get('[data-testid="dispatch-primary-search"]').setValue('Quality failed')
    await settleSearch()
    expect(wrapper.find('[data-testid="dispatch-primary-option-6"]').exists()).toBe(true)
    expect((wrapper.get('[data-testid="dispatch-primary-option-6"]').element as HTMLButtonElement).disabled).toBe(true)
    expect(wrapper.text()).toContain('aiOpsAutoDispatch.qualityBlocked')
    await wrapper.get('[data-testid="dispatch-primary-search"]').setValue('Primary')
    await settleSearch()
    await wrapper.get('[data-testid="dispatch-primary-option-1"]').trigger('click')
    await wrapper.get('[data-testid="dispatch-backup-search"]').setValue('Primary')
    await settleSearch()
    expect(wrapper.find('[data-testid="dispatch-backup-search-option-1"]').exists()).toBe(false)
    await wrapper.get('[data-testid="dispatch-backup-search"]').setValue('Backup')
    await settleSearch()
    expect(wrapper.find('[data-testid="dispatch-backup-search-option-2"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="dispatch-backup-remove-2"]').exists()).toBe(false)
    await wrapper.get('[data-testid="dispatch-backup-search-option-2"]').trigger('click')
    expect(wrapper.find('[data-testid="dispatch-backup-remove-2"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="dispatch-backup-search-option-2"]').exists()).toBe(false)

    await wrapper.get('[data-testid="dispatch-backup-search"]').setValue('missing-account')
    await settleSearch()
    expect(wrapper.text()).toContain('aiOpsAutoDispatch.noMatchingAccounts')
    vi.mocked(aiOpsAutoDispatchAPI.searchCandidates).mockRejectedValueOnce(new Error('network unavailable'))
    await wrapper.get('[data-testid="dispatch-primary-search"]').setValue('server-fail')
    await settleSearch()
    expect(wrapper.text()).toContain('aiOpsAutoDispatch.searchFailed')
    await wrapper.get('[data-testid="dispatch-backup-search"]').setValue('Backup C')
    await settleSearch()
    await wrapper.get('[data-testid="dispatch-backup-search-option-3"]').trigger('click')
    expect(wrapper.find('[data-testid="dispatch-backup-remove-3"]').exists()).toBe(true)
    await wrapper.get('[data-testid="dispatch-backup-up-3"]').trigger('click')
    expect(wrapper.get('[data-testid="dispatch-backup-added-list"]').element.firstElementChild?.textContent).toContain('Backup C')
    await wrapper.get('[data-testid="dispatch-backup-search"]').setValue('')
    expect(wrapper.find('[data-testid="dispatch-backup-remove-2"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="dispatch-backup-remove-3"]').exists()).toBe(true)
    await wrapper.get('[data-testid="dispatch-backup-remove-3"]').trigger('click')
    expect(wrapper.find('[data-testid="dispatch-backup-remove-3"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="dispatch-backup-remove-2"]').exists()).toBe(true)
    await wrapper.get('[data-testid="dispatch-backup-search"]').setValue('Backup C')
    await settleSearch()
    await wrapper.get('[data-testid="dispatch-backup-search-option-3"]').trigger('click')
    await wrapper.get('[data-testid="dispatch-backup-up-3"]').trigger('click')

    await wrapper.get('[data-testid="dispatch-ignore-template"]').setValue('channel_monitor_v2_default')
    expect(wrapper.findAll('[data-testid="dispatch-ignore-category"]:checked')).toHaveLength(ignored.length)
    await wrapper.get('[data-testid="dispatch-consent"]').setValue(true)
    await wrapper.get('[data-testid="dispatch-save"]').trigger('click')
    await flushPromises()

    expect(aiOpsAutoDispatchAPI.save).toHaveBeenCalledWith(expect.objectContaining({
      id: 0, name: 'Pool three', group_id: 0, model: '', ignored_error_categories: expect.arrayContaining(ignored),
      primary: expect.objectContaining({ account_id: 1 }), backups: [expect.objectContaining({ account_id: 3 }), expect.objectContaining({ account_id: 2 })],
    }))
    wrapper.unmount()
  })

  it('shows quality quarantine in pool runtime status', async () => {
    const quarantined = snapshot(policy(9, 'Quarantined pool'))
    quarantined.state.status = 'quality_blocked_primary'
    quarantined.state.quality_blocked_account_ids = [912]
    vi.mocked(aiOpsAutoDispatchAPI.list).mockResolvedValue({
      items: [quarantined], control_enabled: true,
      error_categories: categories, error_ignore_templates: [{ id: 'none', categories: [] }],
    })
    const wrapper = mount(AIOpsAutoDispatchView, { global: { stubs: { Teleport: true } } })
    await flushPromises()
    expect(wrapper.get('[data-testid="dispatch-status"]').isVisible()).toBe(true)
    expect(wrapper.get('[data-testid="dispatch-status"]').text()).toContain('aiOpsAutoDispatch.states.quality_blocked_primary')
    expect(wrapper.get('[data-testid="dispatch-quality-blocked"]').text()).toContain('aiOpsAutoDispatch.qualityBlockedAccounts')
    expect(wrapper.get('[data-testid="dispatch-quality-blocked"]').text()).toContain('#912')
    wrapper.unmount()
  })
})
