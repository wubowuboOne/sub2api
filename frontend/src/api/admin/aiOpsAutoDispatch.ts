import { apiClient } from '../client'
import type { FoundationCandidate } from './aiOpsFoundation'

export interface AutoDispatchAccount { account_id: number; revision: number }
export interface AutoDispatchPolicy {
  id: number
  revision: number
  name: string
  group_id: number
  model: string
  mode: 'disabled' | 'automatic'
  primary: AutoDispatchAccount
  backups: AutoDispatchAccount[]
  error_rate_percent: number
  window_minutes: number
  min_samples: number
  recovery_success_percent: number
  recovery_first_token_p95_ms: number
  recovery_probe_count: number
  probe_interval_seconds: number
  ignored_error_categories: string[]
}
export interface AutoDispatchErrorIgnoreTemplate { id: string; categories: string[] }
export interface AutoDispatchHistory {
  at: string
  kind: string
  account_id?: number
  requests?: number
  errors?: number
  error_rate?: number
  detail: string
}
export interface AutoDispatchProbe {
  id: string
  policy_id: number
  account_id: number
  status: string
  first_token_ms?: number
  created_at: string
  finished_at?: string
}
export interface AutoDispatchState {
  status: string
  active_backup_id?: number
  active_backup_index?: number
  measured_account_id?: number
  requests: number
  errors: number
  error_rate: number
  observed_at?: string
  failover_at?: string
  next_probe_at?: string
  recent_probe_count: number
  recent_probe_success: number
  recent_probe_success_rate: number
  first_token_p95_ms?: number
  last_probe_at?: string
  history: AutoDispatchHistory[]
}
export interface AutoDispatchSnapshot { policy: AutoDispatchPolicy; state: AutoDispatchState; probes: AutoDispatchProbe[] }

export const aiOpsAutoDispatchAPI = {
  async searchCandidates(groupId: number, model: string, query: string, signal?: AbortSignal): Promise<{ candidates: FoundationCandidate[]; truncated: boolean }> {
    return (await apiClient.get('/admin/ops/ai/auto-dispatch/candidates', { params: { group_id: groupId, model, q: query }, signal })).data
  },
  async list(signal?: AbortSignal): Promise<{
    items: AutoDispatchSnapshot[]
    control_enabled: boolean
    error_categories: string[]
    error_ignore_templates: AutoDispatchErrorIgnoreTemplate[]
  }> {
    return (await apiClient.get('/admin/ops/ai/auto-dispatch', { signal })).data
  },
  async save(policy: AutoDispatchPolicy): Promise<AutoDispatchPolicy> {
    return (await apiClient.put('/admin/ops/ai/auto-dispatch', policy)).data
  },
}
