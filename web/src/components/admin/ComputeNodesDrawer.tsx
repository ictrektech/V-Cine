import { useCallback, useEffect, useMemo, useState } from 'react'
import { AlertTriangle, Loader2, Plus, RefreshCw, Server } from 'lucide-react'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Drawer, DrawerContent } from '@/components/ui/drawer'
import { Input } from '@/components/ui/input'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { useTranslation } from '@/i18n'
import { videoAnalysisApi } from '@/api'
import type {
  VideoAnalysisComputeNodesPayload,
  VideoAnalysisComputeSchedulerSettings,
  VideoAnalysisWorkerCheck,
} from '@/types/videoAnalysis'
import { extractErrMsg } from '@/utils/error'
import type { TFunc } from '@/i18n'

// checkVerdict 把「检查」的结论翻成一句话：有效还是无效，以及原因。
function checkVerdict(check: VideoAnalysisWorkerCheck, t: TFunc) {
  switch (check.reason) {
    case 'ok':
      return t('vn.checkOk', { mode: check.mode || '-' })
    case 'not_running':
      return t('vn.checkNotRunning', { state: check.state })
    case 'no_endpoint':
      return t('vn.checkNoEndpoint')
    default:
      return t('vn.checkUnreachable', { detail: check.detail || check.endpoint })
  }
}

interface ComputeNodesDrawerProps {
  open: boolean
  onOpenChange: (open: boolean) => void
}

/**
 * ComputeNodesDrawer 节点管理卡片。
 *
 * 与其他管理抽屉保持同一形态：连接设置在顶部，下面是 Worker 列表与部署入口。
 * 顶部可以填写调度器地址与 token，因为读取节点与部署授权都需要这个身份。
 */
export default function ComputeNodesDrawer({ open, onOpenChange }: ComputeNodesDrawerProps) {
  const { t } = useTranslation()
  const [settings, setSettings] = useState<VideoAnalysisComputeSchedulerSettings | null>(null)
  const [data, setData] = useState<VideoAnalysisComputeNodesPayload | null>(null)
  const [baseURL, setBaseURL] = useState('')
  const [token, setToken] = useState('')
  const [loading, setLoading] = useState(false)
  const [saving, setSaving] = useState(false)
  const [saved, setSaved] = useState(false)
  const [error, setError] = useState('')
  const [busy, setBusy] = useState('')
  const [busyAction, setBusyAction] = useState<'' | 'check' | 'start' | 'stop' | 'delete'>('')
  // 每个 Worker 最近一次「检查」的结论与时间；否则点了没有任何可见变化。
  const [checks, setChecks] = useState<Record<string, { at: string; check: VideoAnalysisWorkerCheck }>>({})
  const [deployOpen, setDeployOpen] = useState(false)
  const [deployNode, setDeployNode] = useState('')
  const [deployProfile, setDeployProfile] = useState('')
  const [deployImage, setDeployImage] = useState('')
  // worker = v-cine 自己的 Worker；另外两个把 video-structure 镜像跑成对应服务。
  const [deployRole, setDeployRole] = useState('worker')
  const [saveDefaultImage, setSaveDefaultImage] = useState(true)
  const [deploying, setDeploying] = useState(false)

  const loadNodes = useCallback(async () => {
    try {
      const res = await videoAnalysisApi.computeNodes()
      setData(res.data.data)
    } catch (e) {
      setError(extractErrMsg(e) || t('vn.loadFailed'))
    }
  }, [t])

  const load = useCallback(async () => {
    setLoading(true)
    setError('')
    try {
      const res = await videoAnalysisApi.getComputeScheduler()
      setSettings(res.data.data)
      setBaseURL(res.data.data.base_url)
      setToken('')
      if (res.data.data.base_url && res.data.data.token_set) {
        await loadNodes()
      }
    } catch (e) {
      setError(extractErrMsg(e) || t('vn.loadFailed'))
    } finally {
      setLoading(false)
    }
  }, [t, loadNodes])

  useEffect(() => {
    if (open) {
      void load()
      setSaved(false)
      setDeployOpen(false)
    }
  }, [open, load])

  const images = useMemo(() => ({ ...(data?.access?.images || {}), ...(data?.images || {}) }), [data])
  const imageProfiles = Object.keys(images)
  const nodes = data?.nodes || []
  const workers = data?.workers || []
  // 节点架构归一化：调度器报 x86_64 / aarch64，也接受 amd64 / arm64。
  const archOf = useCallback(
    (nodeID: string) => {
      const node = nodes.find((item) => item.id === nodeID)
      const raw = (node?.arch || '').toLowerCase()
      if (raw.startsWith('aarch') || raw.startsWith('arm')) return 'aarch64'
      if (raw === 'amd64' || raw === 'x86_64' || raw === 'x64') return 'x86_64'
      // 节点没报架构时按 Profile 推断：amd-* 是 x86_64，其余（arm-*/jetson-*/dgx-spark）是 aarch64。
      const profile = (node?.profile || node?.detected_profile || '').toLowerCase()
      if (profile.startsWith('amd')) return 'x86_64'
      if (profile) return 'aarch64'
      return ''
    },
    [nodes],
  )
  // 默认镜像按「角色 + Profile」取：角色镜像 → 授权清单/旧 worker_images →
  // 视频分析角色用架构默认镜像（出厂值，选中角色就能直接部署）。
  const imageFor = useCallback(
    (role: string, profile: string, nodeID = deployNode) => {
      const saved = data?.role_images?.[role]?.[profile] || images[profile] || ''
      if (saved || role === 'worker') return saved
      const arch = archOf(nodeID)
      return (arch && data?.role_image_defaults?.[arch]) || ''
    },
    [data, images, archOf, deployNode],
  )
  // 镜像可以手填，所以所有节点都可部署；Profile 取节点自身与兼容列表。
  const deployableNodes = nodes
  const profilesForNode = useMemo(() => {
    const node = nodes.find((item) => item.id === deployNode)
    if (!node) return imageProfiles
    const profiles = new Set([node.profile, node.detected_profile, ...(node.compatible_profiles || [])].filter(Boolean))
    return [...profiles]
  }, [imageProfiles, nodes, deployNode])

  const saveConnection = async () => {
    if (!settings) return
    setSaving(true)
    setError('')
    try {
      await videoAnalysisApi.updateComputeScheduler({
        enabled: settings.enabled,
        base_url: baseURL,
        token: token || undefined,
      })
      setSaved(true)
      await load()
    } catch (e) {
      setError(extractErrMsg(e) || t('vn.saveFailed'))
    } finally {
      setSaving(false)
    }
  }

  const openDeploy = () => {
    setDeployOpen(true)
    const first = deployableNodes[0]
    setDeployNode(first?.id || '')
    const profile = first?.profile || first?.detected_profile || ''
    setDeployRole('worker')
    setDeployProfile(profile)
    setDeployImage(imageFor('worker', profile))
  }

  const deploy = async () => {
    if (!deployNode || !deployProfile || !(deployImage.trim() || imageFor(deployRole, deployProfile))) return
    setDeploying(true)
    setError('')
    const image = deployImage.trim() || imageFor(deployRole, deployProfile)
    try {
      await videoAnalysisApi.deployComputeNode({ node_id: deployNode, profile: deployProfile, image, role: deployRole })
      // 顺便把这个「角色 + Profile」的默认镜像记下来，下次部署不用重填。
      if (saveDefaultImage && settings && image && settings.role_images?.[deployRole]?.[deployProfile] !== image) {
        const roleImages = {
          ...(settings.role_images || {}),
          [deployRole]: { ...(settings.role_images?.[deployRole] || {}), [deployProfile]: image },
        }
        await videoAnalysisApi.updateComputeScheduler({ enabled: settings.enabled, base_url: settings.base_url, role_images: roleImages })
        setSettings({ ...settings, role_images: roleImages })
      }
      setDeployOpen(false)
      await loadNodes()
    } catch (e) {
      setError(extractErrMsg(e) || t('vn.deployFailed'))
    } finally {
      setDeploying(false)
    }
  }

  const run = async (id: string, action: 'check' | 'start' | 'stop' | 'delete') => {
    setBusy(id)
    setBusyAction(action)
    setError('')
    try {
      if (action === 'check') {
        const res = await videoAnalysisApi.checkComputeNode(id)
        setChecks((prev) => ({
          ...prev,
          [id]: {
            at: new Date().toLocaleTimeString(undefined, { hour12: false }),
            check: res.data.check,
          },
        }))
      } else if (action === 'start') await videoAnalysisApi.startComputeWorker(id)
      else if (action === 'stop') await videoAnalysisApi.stopComputeWorker(id)
      else await videoAnalysisApi.deleteComputeNode(id)
      await loadNodes()
    } catch (e) {
      setError(extractErrMsg(e) || t('vn.actionFailed'))
    } finally {
      setBusy('')
      setBusyAction('')
    }
  }

  // 视频分析角色有架构默认镜像，只有连它也没有时才提示「未配置默认镜像」。
  const missingImage = Object.keys(images).length === 0 && Object.keys(data?.role_image_defaults || {}).length === 0
  const notConnected = !settings?.token_set || !settings?.base_url

  return (
    <Drawer open={open} onOpenChange={onOpenChange}>
      <DrawerContent size="xl" title={t('vn.title')} description={t('vn.desc')}>
        <div className="space-y-4">
          {loading && !settings && (
            <div className="py-16 text-center" aria-busy="true">
              <Loader2 className="mx-auto animate-spin text-neon" />
            </div>
          )}

          {settings && (
            <>
              {/* 连接设置：读取节点与部署授权都需要这个身份 */}
              <section className="space-y-3 rounded-lg border p-4">
                <div className="flex items-center gap-2">
                  <Server className="h-4 w-4 text-muted-foreground" />
                  <p className="text-sm font-semibold text-theme-primary">{t('vn.connectionTitle')}</p>
                </div>
                <div className="grid gap-3 sm:grid-cols-2">
                  <div className="space-y-1">
                    <span className="text-xs font-medium text-muted-foreground">{t('va.cs.baseUrl')}</span>
                    <Input
                      value={baseURL}
                      onChange={(e) => { setBaseURL(e.target.value); setSaved(false) }}
                      placeholder="http://v-scheduler:8080/scheduler/api/v1"
                    />
                  </div>
                  <div className="space-y-1">
                    <span className="text-xs font-medium text-muted-foreground">{t('va.cs.token')}</span>
                    <Input
                      type="password"
                      value={token}
                      onChange={(e) => { setToken(e.target.value); setSaved(false) }}
                      placeholder={settings.token_set ? t('va.cs.tokenSaved') : t('va.cs.tokenEmpty')}
                    />
                  </div>
                </div>
                <div className="flex flex-wrap items-center gap-2">
                  <Button size="sm" onClick={saveConnection} disabled={saving || !baseURL}>
                    {saving ? <Loader2 className="h-4 w-4 animate-spin" /> : <RefreshCw className="h-4 w-4" />}
                    {t('vn.saveAndLoad')}
                  </Button>
                  <Button variant="outline" size="sm" onClick={loadNodes} disabled={loading || notConnected}>
                    {t('vn.refresh')}
                  </Button>
                  {saved && <span className="text-xs text-emerald-400">{t('vn.saved')}</span>}
                  {notConnected && <span className="text-xs text-amber-400">{t('vn.needConnection')}</span>}
                </div>
              </section>

              {missingImage && (
                <div className="flex items-start gap-2 rounded-lg border border-amber-500/30 bg-amber-500/10 px-4 py-3 text-sm text-amber-500">
                  <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0" />
                  <div>
                    <p className="font-medium">{t('vn.noImageTitle')}</p>
                    <p className="mt-1 text-xs">{t('vn.noImageHint')}</p>
                  </div>
                </div>
              )}
              {data?.nodes_error && (
                <div className="rounded-lg border border-amber-500/30 bg-amber-500/10 px-4 py-3 text-sm text-amber-500">
                  {t('vn.nodesError')}: {data.nodes_error}
                </div>
              )}
              {data?.workers_error && (
                <div className="rounded-lg border border-amber-500/30 bg-amber-500/10 px-4 py-3 text-sm text-amber-500">
                  {t('vn.workersError')}: {data.workers_error}
                </div>
              )}
              {data?.access_error && (
                <div className="rounded-lg border border-amber-500/30 bg-amber-500/10 px-4 py-3 text-sm text-amber-500">
                  {t('vn.accessError')}: {data.access_error}
                </div>
              )}
              {error && <div className="rounded-lg border border-red-500/20 bg-red-500/10 px-4 py-3 text-sm text-red-400">{error}</div>}

              <div className="flex items-center justify-between gap-2">
                <span className="text-xs text-muted-foreground">{t('vn.workersCount', { count: workers.length })}</span>
                <Button size="sm" onClick={openDeploy} disabled={deployableNodes.length === 0 || notConnected}>
                  <Plus className="h-4 w-4" />
                  {t('vn.deploy')}
                </Button>
              </div>

              {/* 部署表单：就地展开，避免抽屉套抽屉 */}
              {deployOpen && (
                <div className="space-y-3 rounded-lg border p-4">
                  <div className="grid gap-3 sm:grid-cols-2">
                    <div className="space-y-1">
                      <span className="text-xs font-medium text-muted-foreground">{t('vn.colNode')}</span>
                      <Select
                        value={deployNode}
                        onValueChange={(id) => {
                          setDeployNode(id)
                          const node = nodes.find((item) => item.id === id)
                          const profile = node?.profile || node?.detected_profile || ''
                          setDeployProfile(profile)
                          setDeployImage(imageFor(deployRole, profile, id))
                        }}
                      >
                        <SelectTrigger className="w-full"><SelectValue placeholder={t('vn.pickNode')} /></SelectTrigger>
                        <SelectContent>
                          {deployableNodes.map((node) => (
                            <SelectItem key={node.id} value={node.id}>
                              {node.name} · {node.profile || node.detected_profile} · {node.gpu_model || node.arch}
                            </SelectItem>
                          ))}
                        </SelectContent>
                      </Select>
                    </div>
                    <div className="space-y-1">
                      <span className="text-xs font-medium text-muted-foreground">{t('vn.colConfig')}</span>
                      <Select value={deployProfile} onValueChange={(profile) => { setDeployProfile(profile); setDeployImage(imageFor(deployRole, profile)) }}>
                        <SelectTrigger className="w-full"><SelectValue placeholder={t('vn.pickProfile')} /></SelectTrigger>
                        <SelectContent>
                          {profilesForNode.map((profile) => (
                            <SelectItem key={profile} value={profile}>{profile}</SelectItem>
                          ))}
                        </SelectContent>
                      </Select>
                    </div>
                    <div className="space-y-1 sm:col-span-2">
                      <span className="text-xs font-medium text-muted-foreground">{t('vn.role')}</span>
                      <Select
                        value={deployRole}
                        onValueChange={(role) => {
                          setDeployRole(role)
                          setDeployImage(imageFor(role, deployProfile))
                        }}
                      >
                        <SelectTrigger className="w-full"><SelectValue /></SelectTrigger>
                        <SelectContent>
                          <SelectItem value="worker">{t('vn.roleWorker')}</SelectItem>
                          <SelectItem value="scene-detect">{t('vn.roleScene')}</SelectItem>
                          <SelectItem value="structure">{t('vn.roleStructure')}</SelectItem>
                        </SelectContent>
                      </Select>
                    </div>
                    <div className="space-y-1 sm:col-span-2">
                      <span className="text-xs font-medium text-muted-foreground">{t('vn.image')}</span>
                      <Input
                        value={deployImage}
                        onChange={(e) => setDeployImage(e.target.value)}
                        placeholder={imageFor(deployRole, deployProfile) || (deployRole === 'worker' ? 'registry.example.com/team/v-cine-worker:orin' : 'registry.example.com/team/video-structure:arm_20261028_efb785b')}
                      />
                      <p className="text-xs text-surface-500">{t('vn.imageHint')}</p>
                      <label className="mt-1 flex items-center gap-2 text-xs text-muted-foreground">
                        <input
                          type="checkbox"
                          checked={saveDefaultImage}
                          onChange={(e) => setSaveDefaultImage(e.target.checked)}
                        />
                        {t('vn.saveDefaultImage')}
                      </label>
                    </div>
                  </div>
                  <div className="flex justify-end gap-2">
                    <Button variant="outline" size="sm" onClick={() => setDeployOpen(false)} disabled={deploying}>{t('common.cancel')}</Button>
                    <Button size="sm" onClick={deploy} disabled={deploying || !deployNode || !deployProfile || !(deployImage.trim() || imageFor(deployRole, deployProfile))}>
                      {deploying && <Loader2 className="h-4 w-4 animate-spin" />}
                      {t('vn.deploy')}
                    </Button>
                  </div>
                </div>
              )}

              <div className="overflow-hidden rounded-lg border">
                <div className="overflow-x-auto">
                  <table className="w-full text-sm">
                    <thead className="bg-muted/40 text-xs uppercase tracking-wide text-muted-foreground">
                      <tr>
                        <th className="px-3 py-2 text-left">{t('vn.colNode')}</th>
                        <th className="px-3 py-2 text-left">{t('vn.colConfig')}</th>
                        <th className="px-3 py-2 text-left">{t('vn.colState')}</th>
                        <th className="px-3 py-2 text-left">{t('vn.colExecutor')}</th>
                        <th className="px-3 py-2 text-left">{t('vn.colAddress')}</th>
                        <th className="px-3 py-2 text-right">{t('vn.colActions')}</th>
                      </tr>
                    </thead>
                    <tbody className="divide-y divide-border">
                      {workers.length === 0 ? (
                        <tr>
                          <td colSpan={6} className="px-3 py-10 text-center text-sm text-muted-foreground">
                            <Server className="mx-auto mb-2 h-5 w-5" />
                            {notConnected ? t('vn.needConnection') : t('vn.empty')}
                          </td>
                        </tr>
                      ) : (
                        workers.map((worker) => {
                          const node = nodes.find((item) => item.id === worker.target_id)
                          const rowBusy = busy === worker.id
                          return (
                            <tr key={worker.id}>
                              <td className="px-3 py-2">
                                <div className="font-medium text-foreground">{node?.name || worker.target_id}</div>
                                <div className="text-xs text-muted-foreground">{node?.address || worker.host}</div>
                              </td>
                              <td className="px-3 py-2">
                                <div>
                                  {worker.profile}
                                  {worker.role && worker.role !== 'worker' && (
                                    <span className="ml-1 text-xs text-muted-foreground">{worker.role}</span>
                                  )}
                                </div>
                                <div className="max-w-[200px] truncate text-xs text-muted-foreground" title={worker.image}>{worker.image}</div>
                              </td>
                              <td className="px-3 py-2">
                                <Badge variant="outline" className={worker.state === 'running' ? 'border-emerald-500/20 text-emerald-400' : ''}>
                                  {worker.state}
                                </Badge>
                                {checks[worker.id] && (
                                  <div className={checks[worker.id].check.ok ? 'mt-1 text-xs text-emerald-400' : 'mt-1 text-xs text-red-400'}>
                                    {checkVerdict(checks[worker.id].check, t)}
                                  </div>
                                )}
                                {checks[worker.id] && (
                                  <div className="text-xs text-muted-foreground">{t('vn.checkedAt', { time: checks[worker.id].at })}</div>
                                )}
                                {worker.last_error && <div className="mt-1 text-xs text-red-400">{worker.last_error}</div>}
                              </td>
                              <td className="px-3 py-2">
                                {worker.executors?.length ? (
                                  <div className="space-y-1">
                                    {worker.executors.map((executor) => (
                                      <div key={executor.executor_id} className="text-xs">
                                        <span className="font-mono">{executor.executor_id}</span>
                                        <span className="ml-1 text-muted-foreground">{executor.task_type}</span>
                                      </div>
                                    ))}
                                  </div>
                                ) : (
                                  <span className="text-xs text-muted-foreground">{t('vn.notRegistered')}</span>
                                )}
                              </td>
                              <td className="px-3 py-2 text-xs text-muted-foreground">{worker.endpoint || '-'}</td>
                              <td className="px-3 py-2">
                                <div className="flex flex-wrap items-center justify-end gap-1">
                                  <Button variant="ghost" size="sm" disabled={rowBusy} onClick={() => run(worker.id, 'check')}>
                                    {rowBusy && busyAction === 'check' && <Loader2 className="h-3.5 w-3.5 animate-spin" />}
                                    {t('vn.check')}
                                  </Button>
                                  <Button variant="ghost" size="sm" disabled={rowBusy} onClick={() => run(worker.id, worker.state === 'running' ? 'stop' : 'start')}>
                                    {rowBusy && (busyAction === 'start' || busyAction === 'stop') && <Loader2 className="h-3.5 w-3.5 animate-spin" />}
                                    {worker.state === 'running' ? t('vn.stop') : t('vn.start')}
                                  </Button>
                                  <Button variant="ghost" size="sm" className="text-red-400" disabled={rowBusy} onClick={() => run(worker.id, 'delete')}>
                                    {rowBusy && busyAction === 'delete' && <Loader2 className="h-3.5 w-3.5 animate-spin" />}
                                    {t('vn.remove')}
                                  </Button>
                                </div>
                              </td>
                            </tr>
                          )
                        })
                      )}
                    </tbody>
                  </table>
                </div>
              </div>
            </>
          )}
        </div>
      </DrawerContent>
    </Drawer>
  )
}
