import { api } from '../lib/api'
import { useFetch } from '../lib/useFetch'
import { Card, CardTitle, Empty, ErrorBox } from '../components/ui/card'

function KV({ k, v }: { k: string; v: string }) {
  return (
    <div className="flex flex-wrap gap-x-3 py-0.5 font-terminal text-xs">
      <span className="text-[#8a8aa0]">{k}</span>
      <span className="break-all">{v}</span>
    </div>
  )
}

export function ConfigPage() {
  const { data, error, loading, reload } = useFetch(() => api.config(), [])
  if (loading) {
    return (
      <Card>
        <CardTitle>config</CardTitle>
        <div className="text-sm text-[#8a8aa0]">loading…</div>
      </Card>
    )
  }
  if (error || !data) {
    return (
      <Card>
        <CardTitle>config</CardTitle>
        <ErrorBox message={error ?? 'no data'} onRetry={reload} />
      </Card>
    )
  }
  const paths = (data.paths ?? {}) as Record<string, string>
  const secrets = (data.secrets_present ?? {}) as Record<string, boolean>
  const services = (data.services ?? {}) as Record<string, { base_url?: string }>
  const hook = (data.hook ?? {}) as Record<string, string | number>
  const browser = (data.browser ?? {}) as Record<string, boolean>
  const flow = (data.browserflow ?? {}) as Record<string, string | number>
  return (
    <div className="grid gap-4">
      <Card>
        <CardTitle>paths & sqlite</CardTitle>
        {Object.keys(paths).length === 0 ? (
          <Empty text="no paths" />
        ) : (
          Object.entries(paths).map(([k, v]) => <KV key={k} k={k} v={String(v)} />)
        )}
        <KV k="version" v={String(data.version ?? '')} />
        <KV k="domain" v={String(data.domain ?? '')} />
        <KV k="provider_hint" v={String(data.provider_hint ?? '')} />
      </Card>
      <Card>
        <CardTitle>services (domains live in config, never code)</CardTitle>
        {Object.keys(services).length === 0 ? (
          <Empty text="no services — services domain omegameta https://host" />
        ) : (
          Object.entries(services).map(([k, v]) => <KV key={k} k={k} v={v.base_url ?? ''} />)
        )}
      </Card>
      <Card>
        <CardTitle>hook & browserflow</CardTitle>
        <KV k="hook.bind" v={String(hook.bind ?? '')} />
        <KV k="hook.port" v={String(hook.port ?? '')} />
        <KV k="browser.proxy_set" v={String(browser.proxy_set ?? false)} />
        <KV k="browser.proxy_url" v={String(browser.proxy_url ?? '')} />
        <KV k="browser.proxy_user" v={String(browser.proxy_user ?? '')} />
        <KV k="browser.proxy_pass" v={String(browser.proxy_pass ?? false)} />
        <KV k="browserflow.max_parallel" v={String(flow.max_parallel ?? '')} />
        <KV k="browserflow.captcha_strategy" v={String(flow.captcha_strategy ?? '')} />
        <KV k="browserflow.profile_photo" v={String(flow.profile_photo ?? '(skip)')} />
      </Card>
      <Card>
        <CardTitle>secrets presence (values never leave secrets.env)</CardTitle>
        {Object.entries(secrets).map(([k, v]) => (
          <KV key={k} k={k} v={v ? 'set' : 'missing'} />
        ))}
      </Card>
    </div>
  )
}
