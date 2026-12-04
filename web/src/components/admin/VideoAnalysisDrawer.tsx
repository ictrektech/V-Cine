import { useCallback, useEffect, useState } from 'react'
import { AlertTriangle, Layers, Loader2, RefreshCw } from 'lucide-react'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Checkbox } from '@/components/ui/checkbox'
import { Separator } from '@/components/ui/separator'
import { Drawer, DrawerContent } from '@/components/ui/drawer'
import { useTranslation } from '@/i18n'
import { Input } from '@/components/ui/input'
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
  // 本地节点默认只读展示，点「编辑」才展开地址输入框，与远端节点保持同一行结构。
  const [editingLocal, setEditingLocal] = useState(false)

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
    } catch (e) {
      setNodes([])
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

  // 节点勾选：同时写入场景检测与结构化的地址；只写探测通过的地址。
  // 主地址为空时，第一个勾选的节点直接提升为主节点，避免用户还要手填地址。
  const nodeIsPrimary = (node: VideoAnalysisCandidateNode): boolean =>
    node.scene_primary ||
    node.structure_primary ||
    (!!settings?.scene_base_url && settings.scene_base_url === node.scene_url) ||
    (!!settings?.structure_base_url && settings.structure_base_url === node.structure_url)

  const nodeSelected = (node: VideoAnalysisCandidateNode): boolean =>
    nodeIsPrimary(node) ||
    (settings?.scene_base_urls ?? []).includes(node.scene_url) ||
    (settings?.structure_base_urls ?? []).includes(node.structure_url)

  const toggleNode = (node: VideoAnalysisCandidateNode, checked: boolean) => {
    if (!settings) return
    const scene = new Set(settings.scene_base_urls ?? [])
    const structure = new Set(settings.structure_base_urls ?? [])
    const next = { ...settings }
    if (checked) {
      if (node.scene_ok) {
        if (!next.scene_base_url) next.scene_base_url = node.scene_url
        else scene.add(node.scene_url)
      }
      if (node.structure_ok) {
        if (!next.structure_base_url) next.structure_base_url = node.structure_url
        else structure.add(node.structure_url)
      }
    } else {
      scene.delete(node.scene_url)
      structure.delete(node.structure_url)
      if (next.scene_base_url === node.scene_url) next.scene_base_url = ''
      if (next.structure_base_url === node.structure_url) next.structure_base_url = ''
    }
    setSettings({ ...next, scene_base_urls: [...scene], structure_base_urls: [...structure] })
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

                  <ul className="mt-3 divide-y">
                    {/* 本地节点：与远端节点同一套行结构，右侧按钮切换编辑地址 */}
                    <li className="flex items-start justify-between gap-3 py-2.5">
                      <div className="min-w-0 space-y-1.5">
                        <div className="flex flex-wrap items-center gap-2">
                          <span className="truncate text-sm text-theme-primary">{t('va.localNode')}</span>
                          <Badge variant="outline" className="text-[10px]">{t('va.primaryNode')}</Badge>
                        </div>
                        <div className="space-y-1.5">
                          <div className="flex flex-wrap items-center gap-2">
                            <span className="text-xs text-muted-foreground">{t('va.sceneAddr')}</span>
                            {editingLocal ? (
                              <Input className="h-8 max-w-sm" value={settings.scene_base_url} onChange={(e) => setSettings({ ...settings, scene_base_url: e.target.value })} disabled={gated} placeholder="http://video-structure-detect:8910" />
                            ) : (
                              <span className="font-mono text-xs text-surface-500">{settings.scene_base_url || '-'}</span>
                            )}
                            {sceneDirty ? (
                              <Badge variant="outline" className="text-[10px] text-muted-foreground">{t('va.unsaved')}</Badge>
                            ) : (
                              <ServiceBadge ok={sceneOk} okText={t('va.installed')} failText={t('va.notInstalled')} />
                            )}
                          </div>
                          <div className="flex flex-wrap items-center gap-2">
                            <span className="text-xs text-muted-foreground">{t('va.structureAddr')}</span>
                            {editingLocal ? (
                              <Input className="h-8 max-w-sm" value={settings.structure_base_url} onChange={(e) => setSettings({ ...settings, structure_base_url: e.target.value })} disabled={gated} placeholder="http://video-structure-detect:8911" />
                            ) : (
                              <span className="font-mono text-xs text-surface-500">{settings.structure_base_url || '-'}</span>
                            )}
                            {structureDirty ? (
                              <Badge variant="outline" className="text-[10px] text-muted-foreground">{t('va.unsaved')}</Badge>
                            ) : (
                              <ServiceBadge ok={structureOk} okText={t('va.installed')} failText={t('va.notInstalled')} />
                            )}
                          </div>
                        </div>
                        {sceneLocalError && (
                          <p className="break-all text-xs text-red-400">Scene：{sceneLocalError}</p>
                        )}
                        {structureLocalError && (
                          <p className="break-all text-xs text-red-400">Structure：{structureLocalError}</p>
                        )}
                      </div>
                      <Button size="sm" variant="outline" onClick={() => setEditingLocal((prev) => !prev)} disabled={gated}>
                        {editingLocal ? t('va.done') : t('va.edit')}
                      </Button>
                    </li>

                    {nodes.map((node) => {
                      const primary = nodeIsPrimary(node)
                      const selectable = node.scene_ok || node.structure_ok
                      return (
                        <li key={node.node_id} className="flex items-center justify-between gap-3 py-2.5">
                          <div className="min-w-0 space-y-1.5">
                            <div className="flex flex-wrap items-center gap-2">
                              <span className="truncate text-sm text-theme-primary">{node.name || node.address}</span>
                              <span className="font-mono text-xs text-surface-500">{node.address}</span>
                              {node.profile && <Badge variant="outline" className="text-[10px]">{node.profile}</Badge>}
                              {primary && <Badge variant="outline" className="text-[10px]">{t('va.primaryNode')}</Badge>}
                            </div>
                            <div className="flex flex-wrap items-center gap-2">
                              <span className="text-xs text-muted-foreground">{t('va.sceneAddr')}</span>
                              <ServiceBadge ok={node.scene_ok} okText={t('va.installed')} failText={t('va.notInstalled')} />
                              <span className="ml-1 text-xs text-muted-foreground">{t('va.structureAddr')}</span>
                              <ServiceBadge ok={node.structure_ok} okText={t('va.installed')} failText={t('va.notInstalled')} />
                            </div>
                          </div>
                          <Checkbox
                            checked={primary || nodeSelected(node)}
                            disabled={primary || !selectable || gated}
                            onCheckedChange={(checked) => toggleNode(node, checked === true)}
                            aria-label={node.name || node.address}
                          />
                        </li>
                      )
                    })}
                  </ul>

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
