import { render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import PluginsPanel from './PluginsPanel'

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

const catalogEntry = {
  id: 'dynamic-security',
  title: 'Dynamic Security',
  description: 'Keeps the security database of the broker.',
  module: '/usr/lib/mosquitto_dynamic_security.so',
  modules: ['/usr/lib/mosquitto_dynamic_security.so'],
  since_version: '2.0',
  reload_kind: 'restart',
  options: [
    {
      name: 'config_file',
      description: 'The database the plugin stores its state in.',
      required: true,
      default: '/mosquitto/config/dynamic-security.json',
      placeholder: true,
    },
  ],
}

// The second plugin is one the catalog does not know: MCM preserves it
// byte-for-byte and never edits it.
const storedPlugins = [
  {
    id: 'dynamic-security',
    module: '/usr/lib/mosquitto_dynamic_security.so',
    options: { config_file: '/mosquitto/config/dynamic-security.json' },
    unknown_options: { something_unknown: 'keep-me' },
  },
  {
    module: '/usr/lib/other_plugin.so',
    unknown_options: { whatever: '1' },
  },
]

function pluginsResponse(plugins: unknown[]) {
  return {
    path: '/var/lib/mosquitto-config/mosquitto.conf',
    version: '2.0',
    catalog: [catalogEntry],
    document: { plugins },
    backend: 'none',
    warnings: [],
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

describe('PluginsPanel', () => {
  const originalFetch = globalThis.fetch

  beforeEach(() => {
    vi.restoreAllMocks()
  })

  afterEach(() => {
    globalThis.fetch = originalFetch
  })

  it('shows the catalog and the plugins the broker loads', async () => {
    globalThis.fetch = installFetchMock({
      'GET /api/v1/broker/plugins': () => jsonResponse(pluginsResponse(storedPlugins)),
    }) as unknown as typeof fetch

    render(<PluginsPanel token="token" onLogout={() => {}} role="auditor" />)

    await waitFor(() => expect(screen.getByLabelText('Module dynamic-security')).toHaveValue('/usr/lib/mosquitto_dynamic_security.so'))
    expect(screen.getAllByText('Dynamic Security').length).toBeGreaterThan(0)
    expect(screen.getByText(/plugin_opt_config_file/)).toBeInTheDocument()
    expect(screen.getByText('no access control')).toBeInTheDocument()
  })

  it('shows an unknown plugin read-only and keeps its options', async () => {
    globalThis.fetch = installFetchMock({
      'GET /api/v1/broker/plugins': () => jsonResponse(pluginsResponse(storedPlugins)),
    }) as unknown as typeof fetch

    render(<PluginsPanel token="token" onLogout={() => {}} role="auditor" />)

    await waitFor(() => expect(screen.getByLabelText('Module dynamic-security')).toBeInTheDocument())
    expect(screen.getByText(/MCM does not know this plugin/)).toBeInTheDocument()
    expect(screen.getByText(/plugin_opt_whatever/)).toBeInTheDocument()
    // The unknown plugin has no editable field.
    expect(screen.queryByLabelText('Module /usr/lib/other_plugin.so')).not.toBeInTheDocument()
    // The option the catalog does not know is preserved and read-only.
    expect(screen.getByText(/plugin_opt_something_unknown/)).toBeInTheDocument()
    expect(screen.queryByLabelText('Option something_unknown dynamic-security')).not.toBeInTheDocument()
  })

  it('refuses the preview to an auditor', async () => {
    globalThis.fetch = installFetchMock({
      'GET /api/v1/broker/plugins': () => jsonResponse(pluginsResponse(storedPlugins)),
    }) as unknown as typeof fetch

    render(<PluginsPanel token="token" onLogout={() => {}} role="auditor" />)

    await waitFor(() => expect(screen.getByLabelText('Module dynamic-security')).toBeInTheDocument())
    expect(screen.getByRole('button', { name: 'Preview' })).toBeDisabled()
  })

  it('enables a plugin of the catalog', async () => {
    globalThis.fetch = installFetchMock({
      'GET /api/v1/broker/plugins': () => jsonResponse(pluginsResponse([])),
    }) as unknown as typeof fetch

    render(<PluginsPanel token="token" onLogout={() => {}} role="operator" />)

    await waitFor(() => expect(screen.getByText(/No plugin is configured/)).toBeInTheDocument())
    await userEvent.click(screen.getByRole('button', { name: 'Enable Dynamic Security' }))

    expect(await screen.findByLabelText('Module dynamic-security')).toHaveValue('/usr/lib/mosquitto_dynamic_security.so')
    expect(screen.getByLabelText('Option config_file dynamic-security')).toHaveValue('/mosquitto/config/dynamic-security.json')
    expect(screen.getByText(/Unsaved changes/)).toBeInTheDocument()
  })

  it('previews the edited plugins and shows the diff', async () => {
    const previewBody = {
      revision_id: 'revision-1',
      kind: 'plugins',
      reload_kind: 'restart',
      requires_restart: true,
      conf_diff: '+plugin /usr/lib/mosquitto_dynamic_security.so',
      changed_directives: ['plugin'],
    }
    let previewRequest: { plugins?: unknown[] } | null = null
    globalThis.fetch = installFetchMock({
      'GET /api/v1/broker/plugins': () => jsonResponse(pluginsResponse(storedPlugins)),
      'POST /api/v1/broker/plugins/preview': (init) => {
        previewRequest = JSON.parse(String(init?.body ?? '{}'))
        return jsonResponse(previewBody)
      },
    }) as unknown as typeof fetch

    render(<PluginsPanel token="token" onLogout={() => {}} role="operator" />)

    await waitFor(() => expect(screen.getByLabelText('Module dynamic-security')).toBeInTheDocument())
    const module = screen.getByLabelText('Module dynamic-security')
    await userEvent.clear(module)
    await userEvent.type(module, '/usr/lib/other/mosquitto_dynamic_security.so')
    await userEvent.click(screen.getByRole('button', { name: 'Preview' }))

    expect(await screen.findByText(/revision revision-1/)).toBeInTheDocument()
    expect(screen.getByText(/Mosquitto loads a plugin at start-up/)).toBeInTheDocument()
    expect(previewRequest).not.toBeNull()
    const sent = (previewRequest as unknown as { plugins: Array<{ module: string }> }).plugins
    expect(sent[0].module).toBe('/usr/lib/other/mosquitto_dynamic_security.so')
  })

  it('applies the reviewed revision with a restart confirmation', async () => {
    let applyRequest: { revision_id?: string; force?: boolean; adopt?: boolean } | null = null
    globalThis.fetch = installFetchMock({
      ...stepUpRoute,
      'GET /api/v1/broker/plugins': () => jsonResponse(pluginsResponse(storedPlugins)),
      'POST /api/v1/broker/plugins/preview': () =>
        jsonResponse({
          revision_id: 'revision-1',
          kind: 'plugins',
          reload_kind: 'restart',
          requires_restart: true,
          conf_diff: '+plugin /usr/lib/mosquitto_dynamic_security.so',
        }),
      'POST /api/v1/broker/plugins/apply': (init) => {
        applyRequest = JSON.parse(String(init?.body ?? '{}'))
        return jsonResponse({ id: 9, status: 'active_verified', kind: 'plugins' })
      },
    }) as unknown as typeof fetch

    render(<PluginsPanel token="token" onLogout={() => {}} role="admin" />)

    await waitFor(() => expect(screen.getByLabelText('Module dynamic-security')).toBeInTheDocument())
    await userEvent.click(screen.getByRole('button', { name: 'Preview' }))

    const applyButton = await screen.findByRole('button', { name: 'Apply' })
    expect(applyButton).toBeDisabled()

    await userEvent.click(screen.getByLabelText('Confirm broker restart'))
    expect(applyButton).toBeDisabled()
    await confirmMFA()
    expect(applyButton).toBeEnabled()
    await userEvent.click(applyButton)

    await waitFor(() => expect(applyRequest).not.toBeNull())
    expect((applyRequest as unknown as { revision_id: string }).revision_id).toBe('revision-1')
    expect((applyRequest as unknown as { force: boolean }).force).toBe(true)
    expect((applyRequest as unknown as { adopt: boolean }).adopt).toBe(true)
    expect(await screen.findByText(/Plugins applied/)).toBeInTheDocument()
  })

  it.each([
    ['active_verified', 'status', /Plugins applied\. The broker was restarted, so the plugins are active\./],
    ['pending_activation', 'status', /only reloaded/],
    ['rolled_back', 'alert', /did not activate; the previous configuration was restored/],
    ['rollback_failed', 'alert', /rollback failed; manual recovery is required/],
    ['failed', 'alert', /apply failed; check the broker/],
    ['', 'status', /activation status is unknown/],
  ])('reports the real outcome of an apply that ended as "%s"', async (status, role, message) => {
    globalThis.fetch = installFetchMock({
      ...stepUpRoute,
      'GET /api/v1/broker/plugins': () => jsonResponse(pluginsResponse(storedPlugins)),
      'POST /api/v1/broker/plugins/preview': () =>
        jsonResponse({ revision_id: 'revision-1', kind: 'plugins', reload_kind: 'restart', requires_restart: false, conf_diff: '+plugin' }),
      'POST /api/v1/broker/plugins/apply': () => jsonResponse({ id: 9, status, kind: 'plugins' }),
    }) as unknown as typeof fetch

    render(<PluginsPanel token="token" onLogout={() => {}} role="admin" />)
    await waitFor(() => expect(screen.getByLabelText('Module dynamic-security')).toBeInTheDocument())
    await userEvent.click(screen.getByRole('button', { name: 'Preview' }))
    await screen.findByRole('button', { name: 'Apply' })
    await confirmMFA()
    await userEvent.click(screen.getByRole('button', { name: 'Apply' }))

    const outcome = await screen.findByText(message)
    expect(outcome.closest('[role="status"], [role="alert"]')).toHaveAttribute('role', role)
    if (status !== 'active_verified') expect(screen.queryByText(/Plugins applied/)).not.toBeInTheDocument()
  })

  it('sends the recent MFA proof with the plugin apply and blocks Apply until it exists', async () => {
    const applyHeaders: HeadersInit[] = []
    globalThis.fetch = installFetchMock({
      ...stepUpRoute,
      'GET /api/v1/broker/plugins': () => jsonResponse(pluginsResponse(storedPlugins)),
      'POST /api/v1/broker/plugins/preview': () =>
        jsonResponse({ revision_id: 'revision-1', kind: 'plugins', reload_kind: 'restart', requires_restart: true, conf_diff: '+plugin /usr/lib/mosquitto_dynamic_security.so' }),
      'POST /api/v1/broker/plugins/apply': (init) => {
        applyHeaders.push(init?.headers ?? {})
        return jsonResponse({ id: 9, status: 'active_verified', kind: 'plugins' })
      },
    }) as unknown as typeof fetch

    render(<PluginsPanel token="token" onLogout={() => {}} role="admin" />)
    await waitFor(() => expect(screen.getByLabelText('Module dynamic-security')).toBeInTheDocument())
    await userEvent.click(screen.getByRole('button', { name: 'Preview' }))

    const applyButton = await screen.findByRole('button', { name: 'Apply' })
    await userEvent.click(screen.getByLabelText('Confirm broker restart'))
    expect(applyButton).toBeDisabled()
    expect(screen.getByText('Confirm MFA above before applying.')).toBeVisible()
    await confirmMFA()
    await userEvent.click(applyButton)

    await waitFor(() => expect(applyHeaders).toHaveLength(1))
    expect(applyHeaders[0]).toEqual(expect.objectContaining({ 'X-MCM-MFA': 'recent-proof' }))
  })

  it('shows the findings of a refused preview', async () => {
    globalThis.fetch = installFetchMock({
      'GET /api/v1/broker/plugins': () => jsonResponse(pluginsResponse(storedPlugins)),
      'POST /api/v1/broker/plugins/preview': () =>
        jsonResponse(
          {
            error: 'plugin configuration is invalid',
            issues: [{ kind: 'missing_option', plugin: 'dynamic-security', option: 'config_file', message: 'the plugin "dynamic-security" needs the option "plugin_opt_config_file"' }],
          },
          400,
        ),
    }) as unknown as typeof fetch

    render(<PluginsPanel token="token" onLogout={() => {}} role="operator" />)

    await waitFor(() => expect(screen.getByLabelText('Module dynamic-security')).toBeInTheDocument())
    await userEvent.click(screen.getByRole('button', { name: 'Preview' }))

    expect(await screen.findByText(/plugin configuration is invalid/)).toBeInTheDocument()
    expect(screen.getByText(/needs the option "plugin_opt_config_file"/)).toBeInTheDocument()
  })

  const twelveSpecs = Array.from({ length: 12 }, (_, i) => {
    const n = String(i + 1).padStart(2, '0')
    return { id: `plugin-${n}`, title: `Plugin ${n}`, module: `/usr/lib/plugin_${n}.so`, reload_kind: 'restart', options: [] }
  })
  function crowdedPlugins(configured: number) {
    return { ...pluginsResponse(twelveSpecs.slice(0, configured).map((spec) => ({ id: spec.id, module: spec.module }))), catalog: twelveSpecs }
  }

  it('pages and filters the supported plugins', async () => {
    globalThis.fetch = installFetchMock({
      'GET /api/v1/broker/plugins': () => jsonResponse(crowdedPlugins(0)),
    }) as unknown as typeof fetch
    const user = userEvent.setup()
    render(<PluginsPanel token="token" onLogout={() => {}} role="operator" />)

    expect(await screen.findByRole('button', { name: 'Enable Plugin 10' })).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Enable Plugin 01' })).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Enable Plugin 11' })).not.toBeInTheDocument()
    const pages = screen.getByRole('navigation', { name: 'supported plugins pages' })
    expect(pages).toHaveTextContent('Page 1 of 2')
    await user.click(within(pages).getByRole('button', { name: 'Next page' }))
    expect(screen.getByRole('button', { name: 'Enable Plugin 12' })).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Enable Plugin 01' })).not.toBeInTheDocument()
    await user.type(screen.getByLabelText('Filter supported plugins'), 'PLUGIN-03')
    expect(screen.getByRole('button', { name: 'Enable Plugin 03' })).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Enable Plugin 12' })).not.toBeInTheDocument()
  })

  it('pages, edits, adds and filters the configured plugins', async () => {
    globalThis.fetch = installFetchMock({
      'GET /api/v1/broker/plugins': () => jsonResponse(crowdedPlugins(11)),
    }) as unknown as typeof fetch
    const user = userEvent.setup()
    render(<PluginsPanel token="token" onLogout={() => {}} role="operator" />)

    await waitFor(() => expect(screen.getByLabelText('Module plugin-01')).toHaveValue('/usr/lib/plugin_01.so'))
    expect(screen.getByLabelText('Module plugin-10')).toBeInTheDocument()
    expect(screen.queryByLabelText('Module plugin-11')).not.toBeInTheDocument()
    const pages = screen.getByRole('navigation', { name: 'configured plugins pages' })
    expect(pages).toHaveTextContent('Page 1 of 2')

    await user.click(within(pages).getByRole('button', { name: 'Next page' }))
    expect(screen.queryByLabelText('Module plugin-01')).not.toBeInTheDocument()
    const module = screen.getByLabelText('Module plugin-11')
    await user.clear(module)
    await user.type(module, '/opt/edited.so')
    expect(screen.getByLabelText('Module plugin-11')).toHaveValue('/opt/edited.so')

    await user.click(within(pages).getByRole('button', { name: 'Previous page' }))
    expect(screen.getByLabelText('Module plugin-01')).toHaveValue('/usr/lib/plugin_01.so')
    const catalogPages = screen.getByRole('navigation', { name: 'supported plugins pages' })
    await user.click(within(catalogPages).getByRole('button', { name: 'Next page' }))
    await user.click(screen.getByRole('button', { name: 'Enable Plugin 12' }))
    expect(screen.getByLabelText('Module plugin-12')).toHaveValue('/usr/lib/plugin_12.so')
    expect(screen.getByRole('navigation', { name: 'configured plugins pages' })).toHaveTextContent('Page 2 of 2')

    await user.type(screen.getByLabelText('Filter configured plugins'), 'plugin_05')
    expect(screen.getByLabelText('Module plugin-05')).toBeInTheDocument()
    expect(screen.queryByLabelText('Module plugin-12')).not.toBeInTheDocument()
  })
})
