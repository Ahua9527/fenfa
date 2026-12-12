import type { Platform, ProvisioningProfile, ReleaseItem } from '../types'
import { archLabel } from './platform'

const PLATFORMS: Record<Platform, string> = { ios: 'iOS', android: 'Android', macos: 'macOS', windows: 'Windows', linux: 'Linux' }
const pad = (n: number) => String(n).padStart(2, '0')
const parseDate = (v?: string) => { if (!v) return null; const d = new Date(v); return Number.isNaN(d.getTime()) ? null : d }

export const platformLabel = (p: Platform | string) => PLATFORMS[p as Platform] || p

// iOS builds report which devices they support; older builds without it are shown as iOS.
export const iosPlatformLabel = (family?: string) => (family === 'ipad' ? 'iPadOS' : family === 'iphone,ipad' ? 'iOS · iPadOS' : 'iOS')
export const joinClasses = (...parts: Array<string | false | null | undefined>) => parts.filter(Boolean).join(' ')
// A parsed APK stores its minSdk API level as "Android 26"; people know the version, "8.0".
// Levels missing here show as "API 37" rather than a guessed version.
const ANDROID_VERSIONS: Record<string, string> = {
  21: '5.0', 22: '5.1', 23: '6.0', 24: '7.0', 25: '7.1', 26: '8.0', 27: '8.1', 28: '9',
  29: '10', 30: '11', 31: '12', 32: '12L', 33: '13', 34: '14', 35: '15', 36: '16',
}

// The server stores parsed minimums with the platform name ("iOS 17.0", "Android 26"); callers add their own.
export function cleanMinOS(v?: string): string {
  const api = /^Android\s+(\d+)$/i.exec(v || '')?.[1]
  if (api) return ANDROID_VERSIONS[api] || `API ${api}`
  return (v || '').replace(/^(iOS|Android)\s+/i, '').replace(/\.0$/, '')
}
export const formatDate = (v?: string) => { const d = parseDate(v); return d ? `${pad(d.getMonth() + 1)}-${pad(d.getDate())}` : '' }
export const formatReleaseTime = (v?: string) => { const d = parseDate(v); return d ? `${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}` : '' }
export const isProfileExpired = (p?: ProvisioningProfile) => { if (!p?.expiration_date) return false; const t = new Date(p.expiration_date).getTime(); return Number.isFinite(t) && t < Date.now() }

// A build still uploading to S3 shows that in place of its size, everywhere.
export function releaseSize(r?: ReleaseItem | null): string {
  if (r?.uploading) return '上传中'
  const b = r?.size_bytes
  if (!b || b <= 0) return ''
  const units = ['B', 'KB', 'MB', 'GB']
  let v = b, u = 0
  while (v >= 1024 && u < 3) { v /= 1024; u++ }
  return `${v.toFixed(v >= 100 || u === 0 ? 0 : 1)} ${units[u]}`
}

// One platform's own version, e.g. "0.2.0 (68)": platforms can sit on different builds.
export const releaseLabel = (r?: ReleaseItem | null) =>
  r?.version ? (r.build ? `${r.version} (${r.build})` : r.version) : ''

export const releaseMeta = (r?: ReleaseItem | null) =>
  r ? [r.version || '', r.build ? `Build ${r.build}` : '', releaseSize(r)].filter(Boolean).join(' · ') : ''

export const changelogLines = (c?: string) =>
  c ? c.split(/\r?\n/).map((l) => l.replace(/^\s*[-*•]\s*/, '').trim()).filter(Boolean) : []

export const firstLine = (c?: string) => changelogLines(c)[0] || ''

export function requirementsLabel(p: Platform, vMin?: string, rMin?: string, prof?: ProvisioningProfile, arch?: string, family?: string): string {
  const m = cleanMinOS(rMin || vMin)
  const ios = family === 'ipad' ? 'iPadOS' : 'iOS'
  if (p === 'ios') return [m ? `${ios} ${m} 或更新` : `需要 ${ios}`,prof?.profile_type === 'ad-hoc' ? 'Ad-Hoc' : prof?.provisions_all_devices ? '企业签名' : ''].filter(Boolean).join(' · ')
  if (p === 'android') return [m ? `Android ${m} 或更新` : '需要 Android', archLabel(arch)].filter(Boolean).join(' · ')
  if (p === 'macos') return m ? `macOS ${m} 或更新` : '需要 macOS'
  if (p === 'windows') return [m ? `Windows ${m} 或更新` : '需要 Windows', '已签名'].filter(Boolean).join(' · ')
  return m ? `Linux ${m} 或更新` : 'Debian / Ubuntu 与通用包'
}

export function extLabel(v: { installer_type?: string }, r?: ReleaseItem | null): string {
  const ext = (v.installer_type || r?.actions?.download || '').toLowerCase()
  if (ext.includes('appimage')) return '.AppImage'
  if (ext.includes('tar.gz')) return '.tar.gz'
  return ['.dmg', '.pkg', '.msi', '.exe', '.deb', '.rpm', '.apk', '.ipa', '.zip'].find((c) => ext.includes(c)) || (v.installer_type ? `.${v.installer_type}` : '')
}
