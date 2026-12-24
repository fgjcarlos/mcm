import { render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import DynSecPanel from './DynSecPanel'

type RouteHandler = (init?: RequestInit) => Response | Promise<Response>

function jsonResponse(body: unknown, status = 200) {
  return new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } })
}

function installFetchMock(routes: Record<string, RouteHandler>) {
  return vi.fn(async (input: string | URL | Request, init?: RequestInit) => {
    const requestUrl = typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url
    const method = init?.method ?? (input instanceof Request ? input.method : 'GET')
    const handler = routes[`${method.toUpperCase()} ${requestUrl}`]
    if (!handler) throw new Error(`Unhandled fetch: ${method} ${requestUrl}`)
    return await handler(init)
  })
}

const document = {
  clients: [
    {
      username: 'alice',
      textname: 'Alice',
      textdescription: '',
      clientid: '',
      password: '',
      password_set: true,
      roles: [{ rolename: 'reader', priority: 0 }],
      groups: [],
      disabled: false,
    },
  ],
  groups: [{ groupname: 'team', textname: '', textdescription: '', roles: [], clients: [{ username: 'alice', priority: 0 }] }],
  roles: [
    {
      rolename: 'reader',
      textname: 'Reader',
      textdescription: '',
      acls: [{ acltype: 'subscribePattern', topic: 'sensors/#', allow: true, priority: 0 }],
    },
  ],
  default_access: { publish_client_send: false, publish_client_receive: true, subscribe: false, unsubscribe: true },
  anonymous_group: 'anonymous',
}

function dynSecState(overrides: Record<string, unknown> = {}) {
  return {
    backend: 'dynamic-security',
    enabled: true,
    management_client: 'mcm',
    document,
    guard: { ok: true, management_client: 'mcm', allowed: ['mcm'], violations: [], reasons: [] },
    warnings: [],
    ...overrides,
  }
}

const stepUpRoute = {
  'POST /api/v1/auth/mfa/step-up': () => jsonResponse({ proof: 'recent-proof', expires_at: new Date(Date.now() + 300000).toISOString() }),
}

async function confirmMFA(user: { type: typeof userEvent.type; click: typeof userEvent.click } = userEvent) {
  await user.type(screen.getByLabelText('MFA code'), '123456')
  await user.click(screen.getByRole('button', { name: 'Verify MFA' }))
  await screen.findByText(/MFA confirmed/)
}

describe('DynSecPanel', () => {
  const originalFetch = globalThis.fetch

  beforeEach(() => {
    vi.restoreAllMocks()
  })

  afterEach(() => {
    globalThis.fetch = originalFetch
  })

  it('shows the clients, the groups and the roles', async () => {
    globalThis.fetch = installFetchMock({
      'GET /api/v1/broker/dynsec': () => jsonResponse(dynSecState()),
    }) as unknown as typeof fetch

    render(<DynSecPanel token="token" onLogout={() => {}} role="auditor" />)

    await waitFor(() => expect(screen.getByLabelText('Username client 1')).toHaveValue('alice'))
    expect(screen.getByLabelText('Name group 1')).toHaveValue('team')
    expect(screen.getByLabelText('Name role 1')).toHaveValue('reader')
    expect(screen.getByLabelText('Topic role 1 1')).toHaveValue('sensors/#')
    expect(screen.getByLabelText('Access type role 1 1')).toHaveValue('subscribePattern')
    expect(screen.getByLabelText('Allow role 1 1')).toHaveValue('true')
  })

  it('never shows a stored password', async () => {
    globalThis.fetch = installFetchMock({
      'GET /api/v1/broker/dynsec': () => jsonResponse(dynSecState()),
    }) as unknown as typeof fetch

    render(<DynSecPanel token="token" onLogout={() => {}} role="auditor" />)

    await waitFor(() => expect(screen.getByLabelText('Password client 1')).toHaveValue(''))
    expect(screen.getByText(/A password is stored/)).toBeInTheDocument()
  })

  it('shows a violation of the management channel as an error', async () => {
    globalThis.fetch = installFetchMock({
      'GET /api/v1/broker/dynsec': () =>
        jsonResponse(
          dynSecState({
            guard: {
              ok: false,
              management_client: 'mcm',
              allowed: ['mcm'],
              violations: ['intruder'],
              reasons: ['the client "intruder" may reach the control channel of the plugin'],
            },
          }),
        ),
    }) as unknown as typeof fetch

    render(<DynSecPanel token="token" onLogout={() => {}} role="auditor" />)

    expect(await screen.findByText('Management channel is open')).toBeInTheDocument()
    expect(screen.getByText('intruder')).toBeInTheDocument()
    expect(screen.getByText(/may reach the control channel of the plugin/)).toBeInTheDocument()
  })

  it('refuses the preview to an auditor', async () => {
    globalThis.fetch = installFetchMock({
      'GET /api/v1/broker/dynsec': () => jsonResponse(dynSecState()),
    }) as unknown as typeof fetch

    render(<DynSecPanel token="token" onLogout={() => {}} role="auditor" />)

    await waitFor(() => expect(screen.getByLabelText('Username client 1')).toBeInTheDocument())
    expect(screen.getByRole('button', { name: 'Preview' })).toBeDisabled()
  })

  it('previews the desired document and shows the plan', async () => {
    let previewRequest: { document?: { clients?: Array<{ username: string }> } } | null = null
    globalThis.fetch = installFetchMock({
      'GET /api/v1/broker/dynsec': () => jsonResponse(dynSecState()),
      'POST /api/v1/broker/dynsec/preview': (init) => {
        previewRequest = JSON.parse(String(init?.body ?? '{}'))
        return jsonResponse({
          plan_id: 'plan-1',
          kind: 'update',
          plan: {
            changes: [
              { kind: 'client', name: 'bob', action: 'create', summary: 'create the client "bob"', commands: [{ command: 'createClient', username: 'bob', password: '********' }] },
            ],
          },
          guard: { ok: true, management_client: 'mcm', allowed: ['mcm'], violations: [], reasons: [] },
          backend: 'dynamic-security',
          has_changes: true,
        })
      },
    }) as unknown as typeof fetch

    render(<DynSecPanel token="token" onLogout={() => {}} role="operator" />)

    await waitFor(() => expect(screen.getByLabelText('Username client 1')).toBeInTheDocument())
    await userEvent.click(screen.getByRole('button', { name: 'Add client' }))
    await userEvent.type(screen.getByLabelText('Username client 2'), 'bob')
    await userEvent.click(screen.getByRole('button', { name: 'Preview' }))

    expect(await screen.findByText(/plan plan-1/)).toBeInTheDocument()
    expect(screen.getByText('create the client "bob"')).toBeInTheDocument()
    expect(screen.getByText('createClient')).toBeInTheDocument()
    expect(previewRequest).not.toBeNull()
    const sent = (previewRequest as unknown as { document: { clients: Array<{ username: string }> } }).document
    expect(sent.clients[1].username).toBe('bob')
  })

  const twelve = (prefix: string) => Array.from({ length: 12 }, (_, i) => `${prefix}${String(i + 1).padStart(2, '0')}`)
  const crowded = {
    ...document,
    clients: twelve('user').map((username) => ({ username, textname: '', textdescription: '', clientid: '', password: '', password_set: false, roles: [], groups: [] })),
    groups: twelve('group').map((groupname) => ({ groupname, textname: '', textdescription: '', roles: [], clients: [] })),
    roles: twelve('role').map((rolename) => ({ rolename, textname: '', textdescription: '', acls: [] })),
  }

  it.each([
    { kind: 'client', field: 'Username', prefix: 'user' },
    { kind: 'group', field: 'Name', prefix: 'group' },
    { kind: 'role', field: 'Name', prefix: 'role' },
  ])('pages, edits, adds and filters the $kind cards', async ({ kind, field, prefix }) => {
    globalThis.fetch = installFetchMock({
      'GET /api/v1/broker/dynsec': () => jsonResponse(dynSecState({ document: crowded })),
    }) as unknown as typeof fetch
    const user = userEvent.setup()
    render(<DynSecPanel token="token" onLogout={() => {}} role="operator" />)

    await waitFor(() => expect(screen.getByLabelText(`${field} ${kind} 1`)).toHaveValue(`${prefix}01`))
    expect(screen.getByLabelText(`${field} ${kind} 10`)).toHaveValue(`${prefix}10`)
    expect(screen.queryByLabelText(`${field} ${kind} 11`)).not.toBeInTheDocument()
    const pages = screen.getByRole('navigation', { name: `${kind}s pages` })
    expect(pages).toHaveTextContent('Page 1 of 2')

    await user.click(within(pages).getByRole('button', { name: 'Next page' }))
    expect(screen.getByLabelText(`${field} ${kind} 11`)).toHaveValue(`${prefix}11`)
    expect(screen.queryByLabelText(`${field} ${kind} 1`)).not.toBeInTheDocument()
    await user.type(screen.getByLabelText(`Text name ${kind} 11`), 'edited')
    expect(screen.getByLabelText(`Text name ${kind} 11`)).toHaveValue('edited')

    await user.click(within(pages).getByRole('button', { name: 'Previous page' }))
    expect(screen.getByLabelText(`Text name ${kind} 1`)).toHaveValue('')
    await user.click(screen.getByRole('button', { name: `Add ${kind}` }))
    expect(screen.getByLabelText(`${field} ${kind} 13`)).toHaveValue('')
    expect(screen.getByRole('navigation', { name: `${kind}s pages` })).toHaveTextContent('Page 2 of 2')

    await user.type(screen.getByLabelText(`Filter ${kind}s by name`), `${prefix.toUpperCase()}05`)
    expect(screen.getByLabelText(`${field} ${kind} 5`)).toHaveValue(`${prefix}05`)
    expect(screen.queryByLabelText(`${field} ${kind} 11`)).not.toBeInTheDocument()
  })

  it('keeps every change of a long plan in a scrollable region', async () => {
    const changes = Array.from({ length: 30 }, (_, i) => ({ kind: 'client', name: `c${i + 1}`, action: 'create', summary: `create the client "c${i + 1}"`, commands: [{ command: `createClient c${i + 1}` }] }))
    globalThis.fetch = installFetchMock({
      'GET /api/v1/broker/dynsec': () => jsonResponse(dynSecState()),
      'POST /api/v1/broker/dynsec/preview': () => jsonResponse({ plan_id: 'plan-1', kind: 'update', plan: { changes }, guard: { ok: true, management_client: 'mcm', allowed: ['mcm'], violations: [], reasons: [] }, backend: 'dynamic-security', has_changes: true }),
    }) as unknown as typeof fetch
    render(<DynSecPanel token="token" onLogout={() => {}} role="operator" />)

    await waitFor(() => expect(screen.getByLabelText('Username client 1')).toBeInTheDocument())
    await userEvent.click(screen.getByRole('button', { name: 'Preview' }))
    const region = await screen.findByRole('region', { name: 'Plan changes' })
    expect(region).toHaveAttribute('tabindex', '0')
    expect(region).toHaveClass('max-h-96', 'overflow-y-auto')
    expect(within(region).getByText('create the client "c1"')).toBeInTheDocument()
    expect(within(region).getByText('create the client "c30"')).toBeInTheDocument()
    expect(within(region).getByText('createClient c30')).toBeInTheDocument()
    expect(screen.queryByRole('navigation', { name: /pages$/ })).not.toBeInTheDocument()
  })

  it('applies the reviewed plan with the same document', async () => {
    let applyRequest: { plan_id?: string; document?: { clients?: Array<{ username: string }> } } | null = null
    globalThis.fetch = installFetchMock({
      ...stepUpRoute,
      'GET /api/v1/broker/dynsec': () => jsonResponse(dynSecState()),
      'POST /api/v1/broker/dynsec/preview': () =>
        jsonResponse({
          plan_id: 'plan-1',
          kind: 'update',
          plan: { changes: [{ kind: 'client', name: 'alice', action: 'update', summary: 'update the client "alice"', commands: [] }] },
          guard: { ok: true, management_client: 'mcm', allowed: ['mcm'], violations: [], reasons: [] },
          backend: 'dynamic-security',
          has_changes: true,
        }),
      'POST /api/v1/broker/dynsec/apply': (init) => {
        applyRequest = JSON.parse(String(init?.body ?? '{}'))
        return jsonResponse({
          plan_id: 'plan-1',
          document,
          guard: { ok: true, management_client: 'mcm', allowed: ['mcm'], violations: [], reasons: [] },
          deployment: { id: 4, status: 'active_verified' },
        })
      },
    }) as unknown as typeof fetch

    render(<DynSecPanel token="token" onLogout={() => {}} role="admin" />)

    await waitFor(() => expect(screen.getByLabelText('Username client 1')).toBeInTheDocument())
    await userEvent.click(screen.getByRole('button', { name: 'Preview' }))

    const applyButton = await screen.findByRole('button', { name: 'Apply' })
    await confirmMFA()
    await userEvent.click(applyButton)

    await waitFor(() => expect(applyRequest).not.toBeNull())
    expect((applyRequest as unknown as { plan_id: string }).plan_id).toBe('plan-1')
    expect((applyRequest as unknown as { document: { clients: Array<{ username: string }> } }).document.clients[0].username).toBe('alice')
    expect(await screen.findByText(/The security database was updated/)).toBeInTheDocument()
  })

  it('shows the adoption path when the broker does not use the plugin', async () => {
    globalThis.fetch = installFetchMock({
      'GET /api/v1/broker/dynsec': () =>
        jsonResponse(
          dynSecState({
            backend: 'file',
            enabled: false,
            guard: { ok: false },
            warnings: ['the dynamic security plugin is not loaded by the broker'],
          }),
        ),
    }) as unknown as typeof fetch

    render(<DynSecPanel token="token" onLogout={() => {}} role="admin" />)

    expect(await screen.findByRole('button', { name: 'Adopt the dynamic security backend' })).toBeInTheDocument()
    expect(screen.getByText('password and ACL files')).toBeInTheDocument()
    expect(screen.getByText(/the password file and the ACL file are dropped/)).toBeInTheDocument()
  })

  it('adopts the backend, shows the credentials once and applies the plan', async () => {
    let applyRequest: { plan_id?: string; document?: unknown } | null = null
    globalThis.fetch = installFetchMock({
      ...stepUpRoute,
      'GET /api/v1/broker/dynsec': () =>
        jsonResponse(dynSecState({ backend: 'file', enabled: false, guard: { ok: false } })),
      'POST /api/v1/broker/dynsec/adopt': () =>
        jsonResponse({
          plan_id: 'plan-adopt',
          kind: 'adopt',
          plan: { changes: [] },
          guard: { ok: true, management_client: 'mcm', allowed: ['mcm'], violations: [], reasons: [] },
          backend: 'file',
          has_changes: true,
          credentials: [{ username: 'bob', password: 'generated_password', reason: 'the password of the client was changed' }],
          config_revision_id: 'revision-9',
          config_diff: '+plugin /usr/lib/mosquitto_dynamic_security.so',
        }),
      'POST /api/v1/broker/dynsec/apply': (init) => {
        applyRequest = JSON.parse(String(init?.body ?? '{}'))
        return jsonResponse({
          plan_id: 'plan-adopt',
          document,
          guard: { ok: true, management_client: 'mcm', allowed: ['mcm'], violations: [], reasons: [] },
          deployment: { id: 5, status: 'active_verified' },
        })
      },
    }) as unknown as typeof fetch

    render(<DynSecPanel token="token" onLogout={() => {}} role="admin" />)

    await screen.findByLabelText('MFA code')
    await confirmMFA()
    await userEvent.click(await screen.findByRole('button', { name: 'Adopt the dynamic security backend' }))

    expect(await screen.findByText(/Copy these now, they are shown once/)).toBeInTheDocument()
    expect(screen.getByText(/bob · generated_password/)).toBeInTheDocument()

    await userEvent.click(screen.getByRole('button', { name: 'Apply' }))

    await waitFor(() => expect(applyRequest).not.toBeNull())
    expect((applyRequest as unknown as { plan_id: string }).plan_id).toBe('plan-adopt')
  })

  it('sends the recent MFA proof with the plan apply and blocks Apply until it exists', async () => {
    const applyHeaders: HeadersInit[] = []
    globalThis.fetch = installFetchMock({
      ...stepUpRoute,
      'GET /api/v1/broker/dynsec': () => jsonResponse(dynSecState()),
      'POST /api/v1/broker/dynsec/preview': () =>
        jsonResponse({
          plan_id: 'plan-1',
          kind: 'update',
          plan: { changes: [{ kind: 'client', name: 'alice', action: 'update', summary: 'update the client "alice"', commands: [] }] },
          guard: { ok: true, management_client: 'mcm', allowed: ['mcm'], violations: [], reasons: [] },
          backend: 'dynamic-security',
          has_changes: true,
        }),
      'POST /api/v1/broker/dynsec/apply': (init) => {
        applyHeaders.push(init?.headers ?? {})
        return jsonResponse({ plan_id: 'plan-1', document, guard: { ok: true }, deployment: { id: 4, status: 'active_verified' } })
      },
    }) as unknown as typeof fetch

    render(<DynSecPanel token="token" onLogout={() => {}} role="admin" />)
    await waitFor(() => expect(screen.getByLabelText('Username client 1')).toBeInTheDocument())
    await userEvent.click(screen.getByRole('button', { name: 'Preview' }))

    const applyButton = await screen.findByRole('button', { name: 'Apply' })
    expect(applyButton).toBeDisabled()
    expect(screen.getByText('Confirm MFA above before applying.')).toBeVisible()
    await confirmMFA()
    await userEvent.click(applyButton)

    await waitFor(() => expect(applyHeaders).toHaveLength(1))
    expect(applyHeaders[0]).toEqual(expect.objectContaining({ 'X-MCM-MFA': 'recent-proof' }))
  })

  it('sends the recent MFA proof with the adoption and its apply', async () => {
    const headers: Record<string, HeadersInit> = {}
    globalThis.fetch = installFetchMock({
      ...stepUpRoute,
      'GET /api/v1/broker/dynsec': () => jsonResponse(dynSecState({ backend: 'file', enabled: false, guard: { ok: false } })),
      'POST /api/v1/broker/dynsec/adopt': (init) => {
        headers.adopt = init?.headers ?? {}
        return jsonResponse({ plan_id: 'plan-adopt', kind: 'adopt', plan: { changes: [] }, guard: { ok: true }, backend: 'file', has_changes: true })
      },
      'POST /api/v1/broker/dynsec/apply': (init) => {
        headers.apply = init?.headers ?? {}
        return jsonResponse({ plan_id: 'plan-adopt', document, guard: { ok: true }, deployment: { id: 5, status: 'active_verified' } })
      },
    }) as unknown as typeof fetch

    render(<DynSecPanel token="token" onLogout={() => {}} role="admin" />)
    const adoptButton = await screen.findByRole('button', { name: 'Adopt the dynamic security backend' })
    expect(adoptButton).toBeDisabled()
    expect(screen.getByText('Confirm MFA above before adopting.')).toBeVisible()
    await confirmMFA()
    await userEvent.click(adoptButton)
    await userEvent.click(await screen.findByRole('button', { name: 'Apply' }))

    await waitFor(() => expect(headers.apply).toBeDefined())
    expect(headers.adopt).toEqual(expect.objectContaining({ 'X-MCM-MFA': 'recent-proof' }))
    expect(headers.apply).toEqual(expect.objectContaining({ 'X-MCM-MFA': 'recent-proof' }))
  })

  it('refuses a change that would open the management channel', async () => {
    globalThis.fetch = installFetchMock({
      'GET /api/v1/broker/dynsec': () => jsonResponse(dynSecState()),
      'POST /api/v1/broker/dynsec/preview': () =>
        jsonResponse(
          {
            error: 'the management channel of the dynamic security plugin would be open',
            guard: {
              ok: false,
              management_client: 'mcm',
              allowed: ['mcm'],
              violations: ['intruder'],
              reasons: ['the client "intruder" may reach the control channel of the plugin'],
            },
          },
          409,
        ),
    }) as unknown as typeof fetch

    render(<DynSecPanel token="token" onLogout={() => {}} role="operator" />)

    await waitFor(() => expect(screen.getByLabelText('Username client 1')).toBeInTheDocument())
    await userEvent.click(screen.getByRole('button', { name: 'Preview' }))

    expect(await screen.findByText(/the management channel of the dynamic security plugin would be open/)).toBeInTheDocument()
    expect(screen.getByText(/may reach the control channel of the plugin/)).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Apply' })).not.toBeInTheDocument()
  })

  const emptyElement = { textname: '', textdescription: '' }
  const named = {
    ...document,
    clients: [
      { ...emptyElement, username: 'a', roles: [{ rolename: 'a', priority: 0 }], groups: [{ groupname: 'a', priority: 0 }] },
      { ...emptyElement, username: 'lector', roles: [{ rolename: 'lector', priority: 0 }], groups: [{ groupname: 'lector', priority: 0 }] },
    ],
    groups: ['a', 'lector'].map((groupname) => ({ ...emptyElement, groupname, roles: [{ rolename: groupname, priority: 0 }], clients: [{ username: groupname, priority: 0 }] })),
    roles: ['a', 'lector'].map((rolename) => ({ ...emptyElement, rolename, acls: [] })),
    anonymous_group: 'lector',
  }
  const kinds = [
    { kind: 'client', field: 'Username' },
    { kind: 'group', field: 'Name' },
    { kind: 'role', field: 'Name' },
  ]

  async function renderNamed(role = 'operator') {
    const sent: Array<typeof named> = []
    globalThis.fetch = installFetchMock({
      ...stepUpRoute,
      'GET /api/v1/broker/dynsec': () => jsonResponse(dynSecState({ document: named })),
      'POST /api/v1/broker/dynsec/preview': (init) => {
        sent.push(JSON.parse(String(init?.body)).document)
        return jsonResponse({ plan_id: 'plan-1', kind: 'update', plan: { changes: [] }, backend: 'dynamic-security', has_changes: true })
      },
    }) as unknown as typeof fetch
    const user = userEvent.setup()
    render(<DynSecPanel token="token" onLogout={() => {}} role={role} />)
    await screen.findByLabelText('Username client 1')
    const preview = async () => {
      const count = sent.length
      await user.click(screen.getByRole('button', { name: 'Preview' }))
      await waitFor(() => expect(sent).toHaveLength(count + 1))
      return sent[count]
    }
    return { user, sent, preview }
  }

  it.each(kinds)('moves only the references of the renamed $kind when typing through another name (S7)', async ({ kind, field }) => {
    const { user, preview } = await renderNamed()
    const input = screen.getByLabelText(`${field} ${kind} 2`)
    await user.clear(input)
    await user.type(input, 'ab')
    expect(input).toHaveFocus()

    const doc = await preview()
    const renamed = (own: string) => (own === kind ? 'ab' : 'lector')
    expect(doc.clients.map((c) => c.username)).toEqual(['a', renamed('client')])
    expect(doc.groups.map((g) => g.groupname)).toEqual(['a', renamed('group')])
    expect(doc.roles.map((r) => r.rolename)).toEqual(['a', renamed('role')])
    expect(doc.clients.map((c) => c.roles[0].rolename)).toEqual(['a', renamed('role')])
    expect(doc.clients.map((c) => c.groups[0].groupname)).toEqual(['a', renamed('group')])
    expect(doc.groups.map((g) => g.roles[0].rolename)).toEqual(['a', renamed('role')])
    expect(doc.groups.map((g) => g.clients[0].username)).toEqual(['a', renamed('client')])
    expect(doc.anonymous_group).toBe(renamed('group'))
  })

  it.each(kinds)('shows a duplicate or empty $kind name as an error and keeps it out of the document (S7)', async ({ kind, field }) => {
    const { user } = await renderNamed('admin')
    await user.click(screen.getByRole('button', { name: 'Preview' }))
    await confirmMFA(user)
    expect(screen.getByRole('button', { name: 'Apply' })).toBeEnabled()
    const input = screen.getByLabelText(`${field} ${kind} 2`)

    await user.clear(input)
    expect(input).toHaveAccessibleDescription('A name is required.')
    await user.type(input, 'a')
    await user.tab()

    expect(input).toHaveValue('a')
    expect(input).toHaveAttribute('aria-invalid', 'true')
    expect(input).toHaveAccessibleDescription(`Another ${kind} already uses this name.`)
    expect(screen.getByRole('button', { name: 'Preview' })).toBeDisabled()
    expect(screen.getByRole('button', { name: 'Apply' })).toBeDisabled()
    expect(screen.getByText(`Fix the name of ${kind} 2 to preview or apply.`)).toBeInTheDocument()
    expect(screen.getAllByRole('heading', { name: 'lector', level: 4 })).toHaveLength(3)
  })

  it('blocks Apply while a name is not committed yet (S7)', async () => {
    const { user } = await renderNamed('admin')
    await user.click(screen.getByRole('button', { name: 'Preview' }))
    await confirmMFA(user)

    await user.type(screen.getByLabelText('Name role 2'), 's')

    expect(screen.getByRole('button', { name: 'Apply' })).toBeDisabled()
  })

  it('keeps a rejected name blocked until it is confirmed, even once it is free (S7)', async () => {
    const { user, preview } = await renderNamed()
    const second = screen.getByLabelText('Name role 2')
    await user.clear(second)
    await user.type(second, 'a')
    await user.type(screen.getByLabelText('Name role 1'), 'z{Enter}')

    expect(second).toHaveAccessibleDescription('Press Enter to keep this name.')
    expect(screen.getByRole('button', { name: 'Preview' })).toBeDisabled()
    await user.type(second, '{Enter}')

    expect(second).not.toHaveAttribute('aria-invalid')
    const doc = await preview()
    expect(doc.roles.map((r) => r.rolename)).toEqual(['az', 'a'])
    expect(doc.clients.map((c) => c.roles[0].rolename)).toEqual(['az', 'a'])
  })

  it.each(kinds)('adds and names two new ${kind}s in a row (S7)', async ({ kind, field }) => {
    const { user, preview } = await renderNamed()
    await user.click(screen.getByRole('button', { name: `Add ${kind}` }))
    await user.click(screen.getByRole('button', { name: `Add ${kind}` }))
    await user.type(screen.getByLabelText(`${field} ${kind} 3`), 'new')
    await user.type(screen.getByLabelText(`${field} ${kind} 4`), 'newer')

    const doc = await preview()
    const names = {
      client: doc.clients.map((c) => c.username),
      group: doc.groups.map((g) => g.groupname),
      role: doc.roles.map((r) => r.rolename),
    }[kind as 'client' | 'group' | 'role']
    expect(names).toEqual(['a', 'lector', 'new', 'newer'])
  })

  it('forgets an invalid name when an element is removed (S7)', async () => {
    const { user } = await renderNamed()
    await user.clear(screen.getByLabelText('Name role 1'))

    await user.click(screen.getByRole('button', { name: 'Remove role role 1' }))

    expect(screen.getByLabelText('Name role 1')).toHaveValue('lector')
    expect(screen.getByRole('button', { name: 'Preview' })).toBeEnabled()
  })
})
