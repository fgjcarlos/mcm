import { useCallback, useEffect, useRef, useState } from 'react'
import MQTTUsersPanel from './features/mqtt-users/MQTTUsersPanel'
import AccountSecurityPanel from './features/mfa/AccountSecurityPanel'
import RecentMFAProvider from './features/mfa/RecentMFAProvider'
import AdminUsersPanel from './features/admin-users/AdminUsersPanel'
import ListenersPanel from './features/broker-config/ListenersPanel'
import CertificatesPanel from './features/broker-config/CertificatesPanel'
import BrokerConfigPanel from './features/broker-config/BrokerConfigPanel'
import SettingsPanel from './features/broker-config/SettingsPanel'
import BridgesPanel from './features/broker-config/BridgesPanel'
import { bodyText, leverPrimary, leverSecondary, notice } from './features/ui/styles'
import PluginsPanel from './features/broker-config/PluginsPanel'
import DynSecPanel from './features/broker-config/DynSecPanel'
import { useAuthSession, type AdminUser } from './features/auth/useAuthSession'
import { LoginScreen } from './features/auth/LoginScreen'
import { authenticatedFetch, isUnauthorizedResponseError } from './features/api/client'
import { ROLE_RANK, type Role } from './features/auth/permissions'
import { PendingChangesAction } from './features/deploy/PendingChangesAction'
import { DeployPanel } from './features/deploy/DeployPanel'
import { DashboardFrame, type NavItem } from './features/dashboard/DashboardFrame'
import DashboardHome from './features/dashboard/DashboardHome'
import { DashboardPanel } from './features/dashboard/DashboardPanel'
import { ACLPanel } from './features/acl/ACLPanel'
import { LogsPanel } from './features/live-feed/LogsPanel'
import { TopicsPanel } from './features/live-feed/TopicsPanel'
import { serializeLogFilterQuery } from './features/live-feed/logFilter'
import { BrokerDiagnosticsPanel } from './features/broker/BrokerDiagnosticsPanel'
import { useBrokerStream } from './features/broker/useBrokerStream'
import { SecurityPanel, type SecurityEvent } from './features/security/SecurityPanel'
import { AuditPanel, type AuditEvent } from './features/audit/AuditPanel'

const deployPendingStorageKey = 'mcm_deploy_pending'

function readDeployPending() {
  try {
    return window.localStorage.getItem(deployPendingStorageKey) === '1'
  } catch {
    return false
  }
}

function persistDeployPending(pending: boolean) {
  try {
    if (pending) {
      window.localStorage.setItem(deployPendingStorageKey, '1')
    } else {
      window.localStorage.removeItem(deployPendingStorageKey)
    }
  } catch {
    // The in-memory state remains authoritative when storage is unavailable.
  }
}

// Simple or advanced navigation, remembered per browser.
const navModeStorageKey = 'mcm_nav_mode'

function readAdvancedMode() {
  try {
    return window.localStorage.getItem(navModeStorageKey) === 'advanced'
  } catch {
    return false
  }
}

function persistAdvancedMode(advanced: boolean) {
  try {
    window.localStorage.setItem(navModeStorageKey, advanced ? 'advanced' : 'simple')
  } catch {
    // The in-memory state remains authoritative when storage is unavailable.
  }
}

// Simple mode shows the entries without `advanced`; advanced mode shows all.
const navItems: NavItem[] = [
  // The home: standalone, above every group.
  {
    id: 'dashboard',
    label: 'Dashboard',
    path: '/dashboard',
    title: 'Live broker snapshot',
    description: 'Connection state and the latest topic traffic from the configured Mosquitto broker.',
  },
  // MQTT Access: the broker clients (devices and apps) and what they may do
  {
    id: 'users',
    group: 'MQTT Access',
    label: 'MQTT users',
    path: '/users',
    title: 'MQTT user directory',
    description: 'Provision MQTT users, toggle account status, reset credentials, and remove stale accounts.',
  },
  {
    id: 'acls',
    group: 'MQTT Access',
    label: 'ACLs',
    path: '/acls',
    title: 'ACL policy workspace',
    description: 'Topic permissions, policy reviews, and audit-safe change workflows.',
  },
  {
    id: 'broker-dynsec',
    group: 'MQTT Access',
    label: 'Dynamic security',
    path: '/broker-dynsec',
    title: 'Dynamic security database',
    description: 'Manage the clients, groups and roles the dynamic security plugin enforces, and watch the management channel of the plugin.',
    minRole: 'auditor',
    advanced: true,
  },
  // Broker: how the broker listens and runs
  {
    id: 'listeners',
    group: 'Broker',
    label: 'Listeners',
    path: '/listeners',
    title: 'MQTT listeners',
    description: 'Manage the broker listener set (TCP and WebSockets).',
    advanced: true,
  },
  {
    id: 'certificates',
    group: 'Broker',
    label: 'Certificates',
    path: '/certificates',
    title: 'Broker TLS certificates',
    description: 'Upload, rotate and activate the TLS material the broker serves.',
    minRole: 'auditor',
    advanced: true,
  },
  {
    id: 'broker-settings',
    group: 'Broker',
    label: 'Broker settings',
    path: '/broker-settings',
    title: 'Persistence, queues, sessions and logging',
    description: 'Edit the general broker settings with the catalog ranges and preview the change before any apply.',
    minRole: 'auditor',
    advanced: true,
  },
  {
    id: 'broker-bridges',
    group: 'Broker',
    label: 'Bridges',
    path: '/broker-bridges',
    title: 'Bridges to remote brokers',
    description: 'Connect this broker to remote brokers, forward topics in both directions and preview the change before any apply.',
    minRole: 'auditor',
    advanced: true,
  },
  {
    id: 'broker-plugins',
    group: 'Broker',
    label: 'Plugins',
    path: '/broker-plugins',
    title: 'Mosquitto plugins',
    description: 'Load the plugins this broker needs, keep the options MCM does not manage untouched and preview the change before any apply.',
    minRole: 'auditor',
    advanced: true,
  },
  {
    id: 'broker-config',
    group: 'Broker',
    label: 'Configuration',
    path: '/broker-config',
    title: 'Broker configuration manager',
    description: 'Import, edit, validate and version mosquitto.conf with explicit adoption before any apply.',
    minRole: 'auditor',
    advanced: true,
  },
  // Changes
  {
    id: 'deploy',
    group: 'Changes',
    label: 'Deploy',
    path: '/deploy',
    title: 'Mosquitto configuration deploy',
    description: 'Preview, apply, and track configuration changes to the Mosquitto broker.',
  },
  {
    id: 'changes',
    group: 'Changes',
    label: 'Configuration revisions',
    path: '/changes',
    title: 'Configuration changes',
    description: 'Review exact configuration revisions, activation results and recoverable copies.',
    minRole: 'auditor',
    advanced: true,
  },
  // Diagnostics
  {
    id: 'topics',
    group: 'Diagnostics',
    label: 'Topics',
    path: '/topics',
    title: 'Topic explorer',
    description: 'Inspect incoming topic names and safe payload previews as messages arrive; optional Sparkplug B and JSON Schema diagnostics inspect messages only and never enforce broker traffic.',
    advanced: true,
  },
  {
    id: 'logs',
    group: 'Diagnostics',
    label: 'Logs',
    path: '/logs',
    title: 'Realtime broker and MCM events',
    description: 'Monitor broker-log entries, connection transitions and MCM operational events as they are ingested.',
  },
  {
    id: 'broker-diagnostics',
    group: 'Diagnostics',
    label: 'Broker diagnostics',
    path: '/broker-diagnostics',
    title: 'Broker diagnostics workspace',
    description: 'Separate MCM observations, broker logs, internal metrics and broker-published system metrics.',
    minRole: 'auditor',
    advanced: true,
  },
  // Panel administration
  {
    id: 'account',
    group: 'Panel administration',
    label: 'Account',
    path: '/account',
    title: 'Account security',
    description: 'Manage two-factor authentication and account security settings.',
  },
  {
    id: 'admin-users',
    group: 'Panel administration',
    label: 'Panel operators',
    path: '/admin-users',
    title: 'Panel operator directory',
    description: 'Manage dashboard operators: provision accounts, assign roles, reset credentials, and deactivate stale users.',
    minRole: 'admin',
    advanced: true,
  },
  {
    id: 'security',
    group: 'Panel administration',
    label: 'Security',
    path: '/security',
    title: 'Recent security events',
    description: 'Review failed admin logins, disabled-user login attempts, protected API failures, and ACL API audit hooks.',
    advanced: true,
  },
  {
    id: 'audit',
    group: 'Panel administration',
    label: 'Audit',
    path: '/audit',
    title: 'Administrative audit log',
    description: 'Review recent administrative changes, actors, affected resources, and outcomes.',
    advanced: true,
  },
]

// The namespaced listing keys (users.q, acl.user...) of a URL query, as a
// query string; Logs and other unnamespaced keys are left out.
function listingQuery(search: string) {
  const params = new URLSearchParams(search)
  for (const key of [...params.keys()]) if (!key.includes('.')) params.delete(key)
  return params.size ? `?${params}` : ''
}

function navIdFromPath(pathname: string) {
  const normalizedPath = pathname.replace(/\/+$/, '') || '/dashboard'
  return navItems.find((item) => item.path === normalizedPath)?.id ?? 'dashboard'
}

function App() {
  const { token, currentUser, restoreFailed, retryRestore, handleLogin, handleLogout, signOut, refreshCurrentUser } = useAuthSession()

  if (!token) {
    return <LoginScreen onLogin={handleLogin} />
  }

  if (!currentUser && restoreFailed) {
    return (
      <div className="flex min-h-screen items-center justify-center bg-frame p-6 text-enamel">
        <div className="max-w-md">
          <div role="alert">
            <h1 className="text-lg font-semibold text-enamel-bright">MCM is not answering</h1>
            <p className={`mt-2 ${bodyText}`}>Your session is still stored in this browser. MCM may be restarting, or the connection to it failed.</p>
          </div>
          <div className="mt-6 flex flex-wrap items-center gap-3">
            <button type="button" className={leverPrimary} onClick={retryRestore}>Try again</button>
            <button type="button" className={leverSecondary} onClick={signOut}>Sign out</button>
          </div>
        </div>
      </div>
    )
  }

  if (!currentUser) {
    return (
      <div className="flex min-h-screen items-center justify-center bg-frame text-enamel">
        <p className="text-sm text-enamel-muted">Restoring session…</p>
      </div>
    )
  }

  return <RecentMFAProvider mfaEnabled={currentUser.mfa_enabled}><Dashboard token={token} currentUser={currentUser} onLogout={handleLogout} onSignOut={signOut} onRefreshUser={refreshCurrentUser} /></RecentMFAProvider>
}

function Dashboard({ token, currentUser, onLogout, onSignOut, onRefreshUser }: { token: string; currentUser: AdminUser; onLogout: () => void; onSignOut: () => void; onRefreshUser: () => void }) {
  const [activeId, setActiveId] = useState<string>(() => navIdFromPath(window.location.pathname))
  const [visitedBroker, setVisitedBroker] = useState(() => ['broker-config', 'changes'].includes(navIdFromPath(window.location.pathname)))
  const [securityEvents, setSecurityEvents] = useState<SecurityEvent[]>([])
  const [securityError, setSecurityError] = useState<string>('')
  const [auditEvents, setAuditEvents] = useState<AuditEvent[]>([])
  const [auditError, setAuditError] = useState<string>('')
  const [deployPending, setDeployPending] = useState(readDeployPending)
  // Opening an advanced view, by URL or by a link, switches to advanced mode.
  const [advanced, setAdvanced] = useState(() => readAdvancedMode() || Boolean(navItems.find((item) => item.id === navIdFromPath(window.location.pathname))?.advanced))
  const nextMutationID = useRef(0)
  const appliedMutationID = useRef(0)
  const activeItem = navItems.find((item) => item.id === activeId) ?? navItems[0]
  const visibleNavItems = navItems.filter((item) => {
    if (item.advanced && !advanced) return false
    if (!item.minRole) return true
    const userRank = ROLE_RANK[currentUser.role as Role] ?? 0
    const minRank  = ROLE_RANK[item.minRole as Role] ?? 0
    return userRank >= minRank
  })
  const {
    brokerStatus,
    streamState,
    topics,
    latestTopic,
    logs,
    uniqueTopicCount,
    liveTrafficMetrics,
    statusFacts,
  } = useBrokerStream(token, onLogout)
  // Set only by the dashboard's "Connect an application" action so the Users
  // panel opens its onboarding journey once; any other navigation clears it.
  const [startOnboarding, setStartOnboarding] = useState(false)
  // Bumped on every navigation, including to the view already open, and used
  // as the key of views that read their state from the URL query (Logs), so
  // they remount and start again from the URL they were opened with.
  const [navigationKey, setNavigationKey] = useState(0)
  // The paged listings keep their search, filters and page in namespaced URL
  // keys (users.q, acl.user, deploy.page...; issue #356). Remember them per
  // panel when leaving it, so opening the panel again restores its context.
  const listingQueries = useRef(new Map<string, string>())

  // search: an optional URL query for the target panel (for example a
  // filtered Logs link from the dashboard). The sidebar passes none, so its
  // links always open the plain panel.
  const handleSelectNav = useCallback((item: NavItem, options?: { startOnboarding?: boolean; search?: string }) => {
    if (item.id === 'broker-config' || item.id === 'changes') setVisitedBroker(true)
    if (item.advanced) setAdvanced(true)
    // Compare path and query together: opening the same view with another
    // filter (a different query) is a new history entry, while opening exactly
    // the current URL again adds none.
    listingQueries.current.set(window.location.pathname, listingQuery(window.location.search))
    const target = `${item.path}${options?.search ?? listingQueries.current.get(item.path) ?? ''}`
    const current = `${window.location.pathname}${window.location.search}`
    if (current !== target) {
      window.history.pushState(null, '', target)
    }
    setStartOnboarding(options?.startOnboarding === true)
    setActiveId(item.id)
    setNavigationKey((current) => current + 1)
  }, [])
  const openPanel = useCallback((id: string, options?: { startOnboarding?: boolean; search?: string }) => {
    const item = navItems.find((candidate) => candidate.id === id)
    if (item) handleSelectNav(item, options)
  }, [handleSelectNav])

  const beginDeployMutation = useCallback(() => {
    nextMutationID.current += 1
    return nextMutationID.current
  }, [])
  const markDeployPending = useCallback((mutationID: number) => {
    if (mutationID <= appliedMutationID.current) return
    setDeployPending(true)
    persistDeployPending(true)
  }, [])
  const clearDeployPending = useCallback((mutationWatermark: number) => {
    if (nextMutationID.current !== mutationWatermark) return
    appliedMutationID.current = mutationWatermark
    setDeployPending(false)
    persistDeployPending(false)
  }, [])

  useEffect(() => persistAdvancedMode(advanced), [advanced])
  const toggleAdvanced = useCallback(() => {
    // Leaving advanced mode on an advanced view goes home, as that view leaves the navigation.
    if (advanced && activeItem.advanced) openPanel('dashboard')
    setAdvanced(!advanced)
  }, [advanced, activeItem, openPanel])

  useEffect(() => {
    const handlePopState = () => {
      const selected = navIdFromPath(window.location.pathname)
      if (selected === 'broker-config' || selected === 'changes') setVisitedBroker(true)
      if (navItems.find((item) => item.id === selected)?.advanced) setAdvanced(true)
      setStartOnboarding(false)
      setActiveId(selected)
      setNavigationKey((current) => current + 1)
    }
    window.addEventListener('popstate', handlePopState)
    return () => window.removeEventListener('popstate', handlePopState)
  }, [])

  useEffect(() => {
    if (activeId !== 'security') return

    authenticatedFetch('/api/v1/security/events?limit=50', { token, onUnauthorized: onLogout })
      .then(async (response) => {
        if (!response.ok) {
          throw new Error('Unable to load security events.')
        }
        return response.json() as Promise<{ events?: SecurityEvent[] }>
      })
      .then((body) => {
        if (!body) return
        setSecurityEvents(body.events ?? [])
        setSecurityError('')
      })
      .catch((error: Error) => {
        if (isUnauthorizedResponseError(error)) return
        setSecurityError(error.message)
      })
  }, [activeId, token, onLogout])

  useEffect(() => {
    if (activeId !== 'audit') return

    authenticatedFetch('/api/v1/audit-events?limit=25', { token, onUnauthorized: onLogout })
      .then(async (response) => {
        if (!response.ok) {
          throw new Error('Failed to load audit events.')
        }
        return response.json() as Promise<{ events?: AuditEvent[] }>
      })
      .then((body) => {
        if (!body) return
        setAuditEvents(body.events ?? [])
        setAuditError('')
      })
      .catch((error: Error) => {
        if (isUnauthorizedResponseError(error)) return
        setAuditError(error.message)
      })
  }, [activeId, token, onLogout])

  return (
    <DashboardFrame
      navItems={visibleNavItems}
      activeItem={activeItem}
      activeId={activeId}
      brokerStatus={brokerStatus}
      statusLoad={statusFacts.load}
      streamState={streamState}
      uniqueTopicCount={uniqueTopicCount}
      logCount={logs.length}
      currentUser={currentUser}
      advanced={advanced}
      onToggleAdvanced={toggleAdvanced}
      onSelectNav={handleSelectNav}
      onLogout={onSignOut}
    >
      {/* The dashboard home shows the pending state in its own card (#359): one caution, not two. */}
      {deployPending && activeId !== 'dashboard' ? (
        <div role="status" aria-live="polite" className={`mt-8 ${notice.caution}`}>
          <p className="flex items-center gap-2 text-sm font-semibold text-lamp"><span aria-hidden="true" className="size-2.5 rounded-full bg-lamp" />Pending deploy</p>
          <p className="mt-2 text-sm text-enamel">User or ACL changes are saved but have not been applied to Mosquitto yet.</p>
          {/* The deploy panel carries its own preview and apply controls, so the
              banner offers the action only on the panels that lack it. */}
          {activeId === 'deploy' ? null : <PendingChangesAction role={currentUser.role} onReview={() => openPanel('deploy')} />}
        </div>
      ) : null}

      {visitedBroker && visibleNavItems.some((item) => item.id === 'broker-config') ? (
        <div hidden={activeId !== 'broker-config' && activeId !== 'changes'}>
          <BrokerConfigPanel token={token} onLogout={onLogout} role={currentUser.role} view={activeId === 'changes' ? 'changes' : 'configuration'} onReview={() => handleSelectNav(navItems.find((item) => item.id === 'changes')!)} />
        </div>
      ) : null}
      {activeId === 'broker-config' || activeId === 'changes' ? null : activeId === 'logs' ? (
        <LogsPanel key={navigationKey} logs={logs} streamState={streamState} />
      ) : activeId === 'broker-diagnostics' ? (
        <BrokerDiagnosticsPanel token={token} onLogout={onLogout} />
      ) : activeId === 'security' ? (
        <SecurityPanel events={securityEvents} error={securityError} />
      ) : activeId === 'audit' ? (
        <AuditPanel events={auditEvents} error={auditError} />
      ) : activeId === 'dashboard' ? (
        <>
          <DashboardHome
            role={currentUser.role}
            brokerStatus={brokerStatus}
            streamState={streamState}
            statusFacts={statusFacts}
            messageCount={liveTrafficMetrics.message_count}
            windowSeconds={liveTrafficMetrics.window_seconds}
            deployPending={deployPending}
            logs={logs}
            onOpenPanel={openPanel}
            onOpenLogs={(filter) => openPanel('logs', { search: serializeLogFilterQuery(filter) })}
            onConnectApplication={() => openPanel('users', { startOnboarding: true })}
          />
          <DashboardPanel metrics={liveTrafficMetrics} topics={topics} latestTopic={latestTopic} />
        </>
      ) : activeId === 'acls' ? (
        <ACLPanel token={token} onLogout={onLogout} role={currentUser.role} onMutationStart={beginDeployMutation} onMutation={markDeployPending} />
      ) : activeId === 'users' ? (
        <MQTTUsersPanel token={token} onLogout={onLogout} role={currentUser.role} startOnboarding={startOnboarding} onMutationStart={beginDeployMutation} onMutation={markDeployPending} onApplyStart={() => nextMutationID.current} onApplySuccess={clearDeployPending} onReviewChanges={() => openPanel('deploy')} />
      ) : activeId === 'listeners' ? (
        <ListenersPanel token={token} onLogout={onLogout} role={currentUser.role} onApplyStart={beginDeployMutation} onApplySuccess={clearDeployPending} />
      ) : activeId === 'certificates' ? (
        <CertificatesPanel token={token} onLogout={onLogout} role={currentUser.role} />
      ) : activeId === 'deploy' ? (
        <DeployPanel token={token} onLogout={onLogout} role={currentUser.role} onApplyStart={() => nextMutationID.current} onApplySuccess={clearDeployPending} />
      ) : activeId === 'broker-settings' ? (
        <SettingsPanel token={token} onLogout={onLogout} role={currentUser.role} />
      ) : activeId === 'broker-bridges' ? (
        <BridgesPanel token={token} onLogout={onLogout} role={currentUser.role} />
      ) : activeId === 'broker-plugins' ? (
        <PluginsPanel token={token} onLogout={onLogout} role={currentUser.role} />
      ) : activeId === 'broker-dynsec' ? (
        <DynSecPanel token={token} onLogout={onLogout} role={currentUser.role} />
      ) : activeId === 'account' ? (
        <AccountSecurityPanel token={token} currentUser={currentUser} onLogout={onLogout} onMFAChange={onRefreshUser} />
      ) : activeId === 'admin-users' ? (
        <AdminUsersPanel token={token} onLogout={onLogout} role={currentUser.role} />
      ) : (
        <TopicsPanel topics={topics} streamState={streamState} />
      )}
    </DashboardFrame>
  )
}

export default App
