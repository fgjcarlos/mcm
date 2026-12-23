export interface ListenerSpec {
  ID: string
  Port: number
  Bind: string
  Protocols: string[]
  Options?: Record<string, string>
  tls_profile?: string
}

export interface ListenerListResponse {
  specs?: ListenerSpec[]
  compose_host_ports?: number[]
  /** Set when MCM cannot write the broker configuration or restart the broker. */
  apply_unavailable_reason?: string
}

export interface ListenerComposeStatus {
  compose_path?: string
  mapped_ports?: number[]
  unmapped_ports?: number[]
  disabled: boolean
}

export interface ListenerIssue {
  kind: string
  listener_id?: string
  message: string
}

export interface ListenerPreviewResult {
  revision_id: string
  base_hash?: string
  rendered_hash?: string
  needs_restart: boolean
  diff: string
  rendered: string
  issues?: Array<ListenerIssue & { directive?: string }>
  warnings?: Array<{ kind: string; listener_id?: string; key?: string; message: string }>
  compose_status?: ListenerComposeStatus
  created_at?: string
}

export interface ListenerApplyRequest {
  revision_id: string
  confirm: boolean
}

export interface ListenerApplyResult {
  revision_id: string
  applied: boolean
}

// Wire types for /api/v1/broker/config/* — see internal/server/broker_config_handlers.go.

export type BrokerConfig = {
  path: string
  body: string
  hash: string
  broker_version?: string
  catalog_version?: string
  capabilities?: Record<string, boolean>
  external_drift?: boolean
  last_verified?: { revision_id: string; hash: string; body: string; verified_at: string } | null
  include_snapshot?: { files?: { path: string; sha256: string }[] }
}

export type ValidationIssue = {
  kind: 'unknown' | 'type' | 'scope' | 'multiplicity' | 'dependency' | 'since_version' | string
  line: number
  directive: string
  message: string
}

export type BrokerConfigPreview = {
  revision_id: string
  base_conf_hash: string
  rendered_conf_hash: string
  conf_diff: string
  conf_body: string
  reload_kind: string
  requires_restart: boolean
  validation_issues: ValidationIssue[]
}

export type BrokerConfigAdoption = {
  id: number | string
  source_path: string
  adopted_by: string
  adopted_at: string
}

export type BrokerConfigApplyRequest = {
  revision_id: string
  force?: boolean
  adopt?: boolean
}

export type DirectiveSpec = {
  name: string
  type: string
  scope: string
  multiplicity: string
  reload_kind: string
  since_version: string
  description: string
  default?: unknown
}

export type CatalogResponse = {
  version: string
  directives: DirectiveSpec[]
}

export type Revision = {
  id: string
  actor: string
  hash: string
  created_at: string
  status: string
  message?: string
  deployment_id?: number
}

export type ConfigApplyResult = {
  id: number
  revision_id?: string
  status: string
  message?: string
}
