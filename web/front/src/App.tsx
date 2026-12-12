import { useEffect, useMemo, useState } from 'react'
import { DesktopPage, mobilePlatformFromQuery } from './components/DesktopPage'
import { AccessGate } from './components/AccessGate'
import { MobilePage } from './components/MobilePage'
import { useClientInfo, useMediaQuery } from './hooks'
import { AccessRequiredError, fetchProduct, unlockProduct } from './lib/api'
import { pickVariant, type ClientInfo } from './lib/platform'
import type { Platform, ProductPayload, VariantItem } from './types'

function productKeyFromPath(): string {
  const p = window.location.pathname.split('/').filter(Boolean)
  return p[0] === 'products' && p[1] ? decodeURIComponent(p[1]) : ''
}

function chooseMobileVariant(vs: VariantItem[], client: ClientInfo, req: Platform | null): VariantItem | null {
  if (req === 'ios' || req === 'android') return pickVariant(vs, req, client.arch)
  if (client.platform === 'ios' || client.platform === 'android') return pickVariant(vs, client.platform, client.arch)
  return pickVariant(vs, 'ios', client.arch) || pickVariant(vs, 'android', client.arch)
}

export function App() {
  const [data, setData] = useState<ProductPayload | null>(null)
  const [error, setError] = useState('')
  const [loading, setLoading] = useState(true)
  const [gate, setGate] = useState<AccessRequiredError | null>(null)
  const [shareInvalid, setShareInvalid] = useState(false)
  const [unlocks, setUnlocks] = useState(0)
  const client = useClientInfo()
  const desktopLayout = useMediaQuery('(min-width: 768px)')
  const params = useMemo(() => new URLSearchParams(window.location.search), [])
  const releaseParam = params.get('r') || ''
  const shareToken = params.get('s') || ''
  const reqPlatform = mobilePlatformFromQuery(params.get('platform'))
  const key = productKeyFromPath()

  useEffect(() => {
    if (!key) { setLoading(false); setError('未指定产品'); return }
    const ac = new AbortController()
    setLoading(true); setError('')
    void (async () => {
      // A share link is exchanged for an access cookie once, before the first load.
      if (shareToken && unlocks === 0) {
        try { await unlockProduct(key, { share: shareToken }) } catch { setShareInvalid(true) }
      }
      const p = await fetchProduct(key, ac.signal)
      setData(p); setGate(null); setLoading(false); document.title = `${p.product.name} · Fenfa`
    })().catch((e: unknown) => {
      if (ac.signal.aborted) return
      setLoading(false)
      if (e instanceof AccessRequiredError) { setGate(e); document.title = `${e.product.name} · Fenfa` }
      else setError(e instanceof Error ? e.message : '加载失败')
    })
    return () => ac.abort()
  }, [key, shareToken, unlocks])

  // While a build is still uploading to S3, re-check now and then so an open page turns
  // installable by itself. Backs off to once a minute and pauses in a background tab.
  const uploading = Boolean(data?.variants.some((v) => v.releases.some((r) => r.uploading)))
  useEffect(() => {
    if (!uploading) return
    const ac = new AbortController()
    let timer = 0, delay = 10_000, busy = false
    const later = () => { timer = window.setTimeout(check, delay); delay = Math.min(delay * 2, 60_000) }
    async function check() {
      window.clearTimeout(timer)
      if (busy || document.hidden) return
      busy = true
      try { setData(await fetchProduct(key, ac.signal)) } catch { /* keep the page as is and try again later */ }
      busy = false
      if (!ac.signal.aborted) later()
    }
    const onVisible = () => { if (!document.hidden) void check() }
    document.addEventListener('visibilitychange', onVisible)
    later()
    return () => { ac.abort(); window.clearTimeout(timer); document.removeEventListener('visibilitychange', onVisible) }
  }, [key, uploading])

  if (loading) return <div className="state-panel"><div className="spinner" aria-hidden="true" /><p>正在打开安装页…</p></div>
  if (gate) return <AccessGate productKey={key} product={gate.product} mode={gate.mode} shareInvalid={shareInvalid} onUnlocked={() => setUnlocks((n) => n + 1)} />
  if (error || !data) {
    return (
      <div className="state-panel state-panel--error">
        <span className="wordmark">Fenfa</span><h1>无法打开此安装页</h1><p>{error || '产品不存在或尚未公开'}</p>
      </div>
    )
  }

  const reqDesktop = reqPlatform === 'macos' || reqPlatform === 'windows' || reqPlatform === 'linux'
  const mobileVariant = chooseMobileVariant(data.variants, client, reqPlatform)
  if ((!(client.ios || client.android) && desktopLayout) || reqDesktop || !mobileVariant) {
    return <DesktopPage data={data} client={client} releaseParam={releaseParam} />
  }

  const latest = mobileVariant.latest_release || mobileVariant.releases[0] || null
  const release = (releaseParam && mobileVariant.releases.find((r) => r.id === releaseParam)) || latest
  if (!release) {
    return (
      <div className="state-panel state-panel--error">
        <span className="wordmark">Fenfa</span><h1>暂无可安装版本</h1><p>此平台还没有发布安装包。</p>
      </div>
    )
  }

  const pinned = Boolean(releaseParam && releaseParam === release.id && latest && release.id !== latest.id)
  // Keyed by build: a re-check that brings a newer build starts its install state afresh,
  // while the same build going from uploading to public keeps it.
  return <MobilePage key={`${mobileVariant.id}:${release.id}`} data={data} variant={mobileVariant} release={release} latest={latest} pinned={pinned} client={client} />
}
