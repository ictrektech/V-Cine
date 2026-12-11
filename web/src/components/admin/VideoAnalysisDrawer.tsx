import { useCallback, useEffect, useState } from 'react'
import { AlertTriangle, Layers, Loader2, RefreshCw } from 'lucide-react'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Checkbox } from '@/components/ui/checkbox'
import { Separator } from '@/components/ui/separator'
import { Drawer, DrawerContent } from '@/components/ui/drawer'
import { Input } from '@/components/ui/input'
import { useTranslation } from '@/i18n'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { Switch } from '@/components/ui/switch'
import { aiApi, videoAnalysisApi } from '@/api'
import type { AIStatus } from '@/types'
import type { VideoAnalysisCandidateNode, VideoAnalysisHealthInfo, VideoAnalysisSettings } from '@/types/videoAnalysis'
import { cn } from '@/lib/utils'
import { useSetupHighlight } from '@/hooks/useSetupHighlight'
import type { SetupTarget } from '@/lib/setupTargets'
import { extractErrMsg } from '@/utils/error'

interface VideoAnalysisDrawerProps {
  open: boolean
  onOpenChange: (open: boolean) => void
  onNavigateToAI: () => void
  /** 从推荐配置跳进来时需要高亮的锚点。 */
  target?: SetupTarget
  targetNonce?: number
}

// 顺序轮转与本地节点是下拉框里的选项，不是真实地址：用固定值区分，
// 否则本地地址与某个节点地址相同时两个选项值重复，会被同时选中。
const rotateValue = '__rotate__'
const localValue = '__local__'

// embeddingModeLabel 后端类型 → 显示名
const embeddingModeLabel = (mode: string): string => {
  const labels: Record<string, string> = { vscheduler: 'V-Scheduler' }
  return labels[mode] ?? mode
}

function ServiceBadge({ ok, okText, failText }: { ok: boolean | null; okText?: string; failText?: string }) {
  const { t } = useTranslation()
  if (ok === null) {
    return <Badge variant="outline" className="text-muted-foreground">{t('va.checking')}</Badge>
  }
  return ok ? (
    <Badge className="border-emerald-500/20 bg-emerald-500/10 text-emerald-400">✓ {okText}</Badge>
  ) : (
    <Badge className="border-red-500/20 bg-red-500/10 text-red-400">
      <AlertTriangle className="mr-1 h-3 w-3" />{failText}
    </Badge>
  )
}

export default function VideoAnalysisDrawer({ open, onOpenChange, onNavigateToAI, target, targetNonce }: VideoAnalysisDrawerProps) {
  const { t } = useTranslation()
  const [health, setHealth] = useState<VideoAnalysisHealthInfo | null>(null)
  const [error, setError] = useState('')
  const [settings, setSettings] = useState<VideoAnalysisSettings | null>(null)
  const [settingsLoading, setSettingsLoading] = useState(false)
  const [saving, setSaving] = useState(false)
  const [saved, setSaved] = useState(false)
  const [aiStatus, setAiStatus] = useState<AIStatus | null>(null)
  const [describeProviderID, setDescribeProviderID] = useState('')
  const [describeModel, setDescribeModel] = useState('')
  // 场景描述自定义模型开关：开启 = 注入 base_url/api_key/model_name，用自选视觉模型；
  // 关闭（默认）= 请求不带模型参数，结构化服务用自己的默认模型直接调上游（成本更低）。
  const [useCustomModel, setUseCustomModel] = useState(false)
  // V-Scheduler 节点发现：节点清单来自调度器，是否装了视频分析服务靠逐节点探测。
  const [nodes, setNodes] = useState<VideoAnalysisCandidateNode[]>([])
  const [nodesLoading, setNodesLoading] = useState(false)
  const [nodesError, setNodesError] = useState('')
  // 远端节点访问不到媒体源时的提示（例如媒体源还是 Docker 网桥地址）。
  const [mediaProblem, setMediaProblem] = useState('')
  // 本地节点地址不在 V-Scheduler 清单里，只有用户主动选「本地节点」时才展开地址输入框。
  const [localEditing, setLocalEditing] = useState<{ scene?: boolean; structure?: boolean }>({})

  const load = useCallback(async () => {
    setError('')
    try {
      const healthRes = await videoAnalysisApi.getHealth()
      setHealth(healthRes.data.data)
    } catch (e) {
      setError(extractErrMsg(e) || t('va.loadStatusFailed'))
    }
  }, [])

  const loadSettings = useCallback(async () => {
    setError('')
    setSaved(false)
    setSettingsLoading(true)
    try {
      const res = await videoAnalysisApi.getSettings()
      setSettings(res.data.data)
    } catch (e) {
      setError(extractErrMsg(e) || t('va.loadSettingsFailed'))
    } finally {
      setSettingsLoading(false)
    }
  }, [])

  const loadAIModels = useCallback(async () => {
    try {
      const res = await aiApi.getStatus()
      setAiStatus(res.data.data)
      const sc = res.data.data.scene_describe_ai
      setDescribeProviderID(sc?.provider_id || '')
      setDescribeModel(sc?.model || '')
      setUseCustomModel(!!sc?.provider_id && !!sc?.model)
    } catch {
      // AI 服务不可用时模型选择保持为空
    }
  }, [])

  const loadNodes = useCallback(async () => {
    setNodesLoading(true)
    setNodesError('')
    try {
      const res = await videoAnalysisApi.availableNodes()
      setNodes(res.data.data.items || [])
      setMediaProblem(res.data.data.media_problem || '')
    } catch (e) {
      setNodes([])
      setMediaProblem('')
      setNodesError(extractErrMsg(e) || t('va.nodeDiscoverFailed'))
    } finally {
      setNodesLoading(false)
    }
  }, [t])

  useEffect(() => {
    if (open) {
      load()
      loadSettings()
      loadAIModels()
      loadNodes()
    }
  }, [open, load, loadSettings, loadAIModels, loadNodes])

  // 健康探测针对的是已保存的地址；输入框改过但未保存时不能沿用旧结论。
  const sameURL = (a?: string, b?: string) => (a || '').replace(/\/+$/, '') === (b || '').replace(/\/+$/, '')
  // health 没有地址说明服务没起来，此时无法比较，按普通徽标处理。
  const sceneDirty = !!settings && !!health?.scene_base_url && !sameURL(health.scene_base_url, settings.scene_base_url)
  const structureDirty =
    !!settings && !!health?.structure_base_url && !sameURL(health.structure_base_url, settings.structure_base_url)
  // 本地节点只看主节点自己的探测结果：多节点时 health.scene 只要任意节点应答就算可用。
  const sceneFallback = health ? (health.available ? health.scene?.status === 'ok' : false) : null
  const structureFallback = health ? (health.available ? health.structure?.status === 'ok' : false) : null
  const sceneOk = !health
    ? null
    : health.scene_primary
      ? health.scene_primary.status === 'ok'
      : health.scene_primary_error
        ? false
        : sceneFallback
  const structureOk = !health
    ? null
    : health.structure_primary
      ? health.structure_primary.status === 'ok'
      : health.structure_primary_error
        ? false
        : structureFallback
  const sceneLocalError = health?.scene_primary_error || health?.scene_error || ''
  const structureLocalError = health?.structure_primary_error || health?.structure_error || ''
  const embeddingOk = health ? (health.available ? health.embedding_available === true : false) : null
  const visionModels = (aiStatus?.providers || []).flatMap(p =>
    p.models.filter(m => m.is_vision).map(m => ({ providerID: p.id, providerName: p.name, model: m.name }))
  )

  // 顺序轮转：主地址放本地节点（没有则放第一个可用节点），其余节点进附加列表按顺序分摊。
  const selectNode = (role: 'scene' | 'structure', value: string) => {
    if (!settings) return
    const isScene = role === 'scene'
    const localURL = (isScene ? settings.scene_local_url : settings.structure_local_url) || ''
    const extras = (isScene ? settings.scene_base_urls : settings.structure_base_urls) ?? []
    const available = nodes
      .filter((node) => (isScene ? node.scene_ok : node.structure_ok))
      .map((node) => (isScene ? node.scene_url : node.structure_url))

    let base = value === localValue ? localURL : value
    let nextExtras: string[] = []
    if (value === rotateValue) {
      base = localURL || available[0] || ''
      // 保留已有但这次没探测到的附加节点，避免静默丢掉配置里的节点。
      nextExtras = [...new Set([...extras, ...available])].filter((url) => url !== base)
    }
    setLocalEditing((prev) => ({ ...prev, [role]: value === localValue }))

    setSettings({
      ...settings,
      ...(isScene
        ? { scene_base_url: base, scene_base_urls: nextExtras }
        : { structure_base_url: base, structure_base_urls: nextExtras }),
    })
    setSaved(false)
  }

  // 本地节点地址由界面填写：同时写本地字段与主地址（本地节点生效时主地址就是它）。
  const setLocalAddress = (role: 'scene' | 'structure', url: string) => {
    if (!settings) return
    setSettings(
      role === 'scene'
        ? { ...settings, scene_local_url: url, scene_base_url: url }
        : { ...settings, structure_local_url: url, structure_base_url: url },
    )
    setSaved(false)
  }

  const save = async () => {
    if (!settings) return
    setSaving(true)
    setError('')
    try {
      await videoAnalysisApi.updateSettings(settings)
      // 开启且选了模型才写入；关闭时清空 —— 后端 ensureDescribeJob 按
      // scene_describe_ai.model 非空注入模型，不清空则关闭不生效。
      if (useCustomModel && describeProviderID && describeModel) {
        await aiApi.updateConfig({ scene_describe_ai: { provider_id: describeProviderID, model: describeModel } })
      } else if (!useCustomModel) {
        await aiApi.updateConfig({ scene_describe_ai: { provider_id: '', model: '' } })
      }
      setSaved(true)
      await load()
      await loadAIModels()
      await loadNodes()
    } catch (e) {
      setError(extractErrMsg(e) || t('va.saveFailed'))
    } finally {
      setSaving(false)
    }
  }

  // 总开关关闭时，依赖设置整组禁用（保持可见，便于发现要配置的内容）
  const gated = !settings || !settings.enabled

  // 推荐配置跳转：滚动到目标设置项并高亮。
  useSetupHighlight(target, targetNonce, open)

  return (
    <Drawer open={open} onOpenChange={onOpenChange}>
      <DrawerContent size="xl" title={t('va.title')} description={t('admin.ovCardVaDesc')}>
        <div className="space-y-5">
          {settingsLoading && !settings && (
            <div className="py-16 text-center" aria-busy="true">
              <Loader2 className="mx-auto animate-spin text-neon" />
              <p className="mt-2 text-sm text-surface-400">{t('va.loading')}</p>
            </div>
          )}

          {settings && (
            <>
              {/* 总开关：主视觉，第一眼焦点 */}
              <div className="flex items-center justify-between gap-4 rounded-lg border p-4" data-setup-target="video-analysis">
                <div className="space-y-0.5">
                  <p className="text-sm font-semibold text-theme-primary">{t('va.enableTitle')}</p>
                  <p className="text-xs text-surface-500">{t('va.enableDesc')}</p>
                </div>
                <Switch checked={settings.enabled} onCheckedChange={(checked) => setSettings({ ...settings, enabled: checked })} />
              </div>

              {/* 节点：本地节点就是主节点，其余来自 V-Scheduler；是否装了视频分析服务靠逐节点 /api/health 探测 */}
              <section aria-disabled={gated} className={cn('space-y-3 transition-opacity', gated && 'pointer-events-none opacity-50')}>
                <div className="rounded-lg border p-5">
                  <div className="flex items-start justify-between gap-3">
                    <div className="min-w-0 space-y-1">
                      <h3 className="text-xs font-semibold uppercase tracking-wide text-[var(--text-tertiary)]">{t('va.nodes')}</h3>
                      <p className="text-xs leading-relaxed text-muted-foreground">{t('va.nodesDesc')}</p>
                    </div>
                    <Button size="sm" variant="outline" onClick={loadNodes} disabled={nodesLoading || gated}>
                      <RefreshCw className={cn('mr-1 h-3.5 w-3.5', nodesLoading && 'animate-spin')} />
                      {t('va.discoverNodes')}
                    </Button>
                  </div>

                  <div className="mt-3 space-y-3">
                    {(['scene', 'structure'] as const).map((role) => {
                      const isScene = role === 'scene'
                      const current = isScene ? settings.scene_base_url : settings.structure_base_url
                      const localURL = (isScene ? settings.scene_local_url : settings.structure_local_url) || ''
                      const extras = (isScene ? settings.scene_base_urls : settings.structure_base_urls) ?? []
                      const rotating = extras.length > 0
                      const dirty = isScene ? sceneDirty : structureDirty
                      const ok = isScene ? sceneOk : structureOk
                      // 列表只留可用的：该角色地址存在 + 探测通过。自管部署只有一个角色的地址。
                      // 当前已保存的地址即使不可用也保留，否则下拉框会显示为空。
                      const currentURL = current || ''
                      const nodeOptions = nodes
                        .filter((node) => {
                          const url = isScene ? node.scene_url : node.structure_url
                          if (!url) return false
                          return url === currentURL || (isScene ? node.scene_ok : node.structure_ok)
                        })
                        .map((node) => ({
                          value: isScene ? node.scene_url : node.structure_url,
                          label: node.profile ? `${node.name || node.address} · ${node.profile}` : node.name || node.address,
                          available: isScene ? node.scene_ok : node.structure_ok,
                        }))
                      // 已保存但不在发现列表里的地址（节点已下线）也要能回选。
                      const known = new Set([...nodeOptions.map((option) => option.value), localURL])
                      const preserved = current && !known.has(current) ? [current] : []
                      // 本地地址等于某个节点地址时，那个节点行才是当前选择；本地地址由用户主动选择后才进入编辑。
                      const inferredLocal = !localURL || current === localURL
                        ? (localURL ? !nodeOptions.some((option) => option.value === localURL) : current === '')
                        : false
                      const localActive = !rotating && (localEditing[role] ?? inferredLocal)
                      const selected = rotating ? rotateValue : localActive ? localValue : current || undefined
                      return (
                        <div key={role}>
                          <div className="mb-1 flex items-center gap-2">
                            <span className="text-xs font-medium text-muted-foreground">{isScene ? t('va.sceneNode') : t('va.structureNode')}</span>
                            {dirty ? (
                              <Badge variant="outline" className="text-[10px] text-muted-foreground">{t('va.unsaved')}</Badge>
                            ) : (
                              <ServiceBadge ok={ok} okText={t('va.installed')} failText={t('va.notInstalled')} />
                            )}
                          </div>
                          <Select value={selected} onValueChange={(value) => selectNode(role, value)} disabled={gated}>
                            <SelectTrigger><SelectValue placeholder={t('va.selectNode')} /></SelectTrigger>
                            <SelectContent>
                              <SelectItem value={rotateValue}>{t('va.rotate')}</SelectItem>
                              <SelectItem value={localValue}>
                                {t('va.localNode')}
                                <span className="ml-2 font-mono text-[11px] text-muted-foreground">{localURL.replace(/^https?:\/\//, '') || t('va.localNodeUnset')}</span>
                              </SelectItem>
                              {preserved.map((url) => (
                                <SelectItem key={url} value={url}>
                                  {url.replace(/^https?:\/\//, '')}
                                  <span className="ml-2 text-[11px] text-muted-foreground">{t('va.savedValue')}</span>
                                </SelectItem>
                              ))}
                              {nodeOptions.map((option) => (
                                <SelectItem key={option.value} value={option.value} disabled={!option.available}>
                                  {option.label}
                                  <span className="ml-2 font-mono text-[11px] text-muted-foreground">{option.value.replace(/^https?:\/\//, '')}</span>
                                </SelectItem>
                              ))}
                            </SelectContent>
                          </Select>
                          {localActive && (
                            <Input
                              className="mt-1 h-8 max-w-sm font-mono text-xs"
                              value={localURL}
                              onChange={(e) => setLocalAddress(role, e.target.value)}
                              disabled={gated}
                              placeholder={isScene ? 'http://video-structure-detect:8910' : 'http://video-structure-detect:8911'}
                            />
                          )}
                          {rotating && (
                            <p className="mt-1 text-[11px] text-surface-500">
                              {t('va.rotateOrder', { list: [current, ...extras].filter(Boolean).map((url) => url.replace(/^https?:\/\//, '')).join(' → ') })}
                            </p>
                          )}
                        </div>
                      )
                    })}
                    {mediaProblem && (
                      <p className="flex items-start gap-1.5 break-all text-xs text-amber-400">
                        <AlertTriangle className="mt-0.5 h-3 w-3 shrink-0" />
                        {mediaProblem}
                      </p>
                    )}
                    {sceneLocalError && <p className="break-all text-xs text-red-400">Scene：{sceneLocalError}</p>}
                    {structureLocalError && <p className="break-all text-xs text-red-400">Structure：{structureLocalError}</p>}
                  </div>

                  {nodesError && <p className="mt-2 break-all text-xs text-surface-500">{nodesError}</p>}
                  {!nodesError && !nodesLoading && nodes.length === 0 && (
                    <p className="mt-2 text-xs text-surface-500">{t('va.noNodes')}</p>
                  )}
                </div>

                {/* V-Scheduler 视觉嵌入：突出模型标识，仅表明探测可达性 */}
                <div className="rounded-lg border bg-muted/40 p-5">
                  <div className="flex items-start justify-between gap-3">
                    <div className="min-w-0 space-y-1">
                      <div className="flex items-center gap-2">
                        <Layers className="h-4 w-4 shrink-0 text-muted-foreground" />
                        <p className="text-sm font-medium text-foreground">{t('va.embedModel')}</p>
                      </div>
                      <div className="flex flex-wrap items-center gap-2 pt-1">
                        <code className="rounded bg-muted px-2 py-0.5 font-mono text-sm text-foreground">
                          {health?.embedding_model || '-'}
                        </code>
                        {health?.embedding_mode && (
                          <span className="inline-flex items-center rounded-md border bg-card px-2 py-0.5 text-xs font-medium text-muted-foreground">
                            {t('va.embedLine', { mode: embeddingModeLabel(health.embedding_mode) })}
                          </span>
                        )}
                      </div>
                      <p className="max-w-xl pt-1 text-xs leading-relaxed text-muted-foreground">
                        {t('va.embedDesc')}
                      </p>
                    </div>
                    <ServiceBadge ok={embeddingOk} okText={t('va.available')} failText={t('va.unavailable')} />
                  </div>
                  {health?.embedding_error && !embeddingOk && (
                    <p className="mt-2 flex items-start gap-1.5 break-all text-xs text-red-400">
                      <AlertTriangle className="mt-0.5 h-3 w-3 shrink-0" />
                      {health.embedding_error}
                    </p>
                  )}
                </div>
              </section>

              <Separator />

              <Separator />

              {/* 功能开关 */}
              <section aria-disabled={gated} className={cn('space-y-3 transition-opacity', gated && 'pointer-events-none opacity-50')}>
                <h3 className="text-xs font-semibold uppercase tracking-wide text-[var(--text-tertiary)]">{t('va.featuresTitle')}</h3>
                <div className="flex items-center justify-between gap-4">
                  <div className="space-y-0.5">
                    <p className="text-sm font-semibold text-theme-primary">{t('va.remoteTitle')}</p>
                    <p className="text-xs text-surface-500">{t('va.remoteDesc')}</p>
                  </div>
                  <Switch checked={settings.remote_video_enabled} onCheckedChange={(checked) => setSettings({ ...settings, remote_video_enabled: checked })} disabled={gated} />
                </div>
                <Separator />
                <div className="flex items-center justify-between gap-4" data-setup-target="describe">
                  <div className="space-y-0.5">
                    <p className="text-sm font-semibold text-theme-primary">{t('va.sceneDescTitle')}</p>
                    <p className="text-xs text-surface-500">{t('va.sceneDescDesc')}</p>
                  </div>
                  <Switch checked={settings.describe_enabled} onCheckedChange={(checked) => setSettings({ ...settings, describe_enabled: checked })} disabled={gated} />
                </div>
                {settings.describe_enabled && (
                  <div className="space-y-1">
                    <div className="flex items-center justify-between gap-4">
                      <div className="space-y-0.5">
                        <div className="text-xs font-medium text-muted-foreground">{t('va.customVlm')}</div>
                        <p className="text-xs text-surface-500">{t('va.customVlmHint')}</p>
                      </div>
                      {/* shadcn/ui Checkbox：小号，区别于上层 section 级 Switch，视觉上表达从属关系 */}
                      <Checkbox
                        checked={useCustomModel}
                        onCheckedChange={(v) => setUseCustomModel(v === true)}
                        disabled={gated}
                      />
                    </div>
                    {!useCustomModel ? null : visionModels.length === 0 ? (
                      <p className="text-xs text-muted-foreground">
                        {t('va.noVlmModel')}
                        <button type="button" onClick={onNavigateToAI} className="underline-offset-2 hover:text-neon hover:underline">
                          {t('va.goAiConfig')}
                        </button>
                      </p>
                    ) : (
                      <Select
                        value={describeProviderID && describeModel ? `${describeProviderID}::${describeModel}` : ''}
                        onValueChange={(val) => {
                          if (val) {
                            const [pid, ...rest] = val.split('::')
                            setDescribeProviderID(pid)
                            setDescribeModel(rest.join('::'))
                          }
                        }}
                      >
                        <SelectTrigger className="w-full" disabled={gated}><SelectValue placeholder={t('va.pickDescModel')} /></SelectTrigger>
                        <SelectContent>
                          {visionModels.map((m, idx) => (
                            <SelectItem key={idx} value={`${m.providerID}::${m.model}`}>{m.model} ({m.providerName})</SelectItem>
                          ))}
                        </SelectContent>
                      </Select>
                    )}
                  </div>
                )}
              </section>

              {/* 保存 */}
              <div className="flex items-center justify-end gap-3">
                {saved && <span className="text-xs text-emerald-400">{t('va.savedHint')}</span>}
                <Button onClick={save} disabled={saving}>
                  <RefreshCw className={cn('h-4 w-4', saving && 'animate-spin')} />
                  {t('va.saveBtn')}
                </Button>
              </div>
            </>
          )}

          {error && (
            <div className="rounded-lg border border-red-500/20 bg-red-500/10 px-4 py-3 text-sm text-red-400">{error}</div>
          )}
        </div>
      </DrawerContent>
    </Drawer>
  )
}
