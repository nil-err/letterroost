import { useCallback, useEffect, useState, type FormEvent } from 'react'
import {
  AtSign,
  Ban,
  Check,
  CheckCircle2,
  ChevronDown,
  ChevronRight,
  Copy,
  ExternalLink,
  Filter,
  History,
  KeyRound,
  Loader2,
  Play,
  Plus,
  RefreshCw,
  ShieldAlert,
  Star,
  Trash2,
  X,
} from '../icons'
import { api, ApiError } from '../api'
import type {
  AccountDTO,
  AccountIdentityDTO,
  AccountTestResponse,
  AuthMe,
  OAuthProviderReadiness,
  OAuthStartResponse,
  RuleDryRunResponse,
  TriageRuleDTO,
} from '../types'
import { parseRouteHash, type SettingsTab } from '../navigation'
import { formatFullDateTime, remoteRemoveModeLabel, syncLampClass } from '../utils'
import { SecurityTokensPanel } from './SecurityTokensPanel'
import { ThemeToggle } from './ThemeToggle'
import { WebhookSettingsPanel } from './WebhookSettingsPanel'

interface SettingsViewProps {
  me: AuthMe | null
  reauthExpiresAt: string | null
  onRequestReauth: () => void
  onAllSessionsRevoked: () => void
  onTotpChanged: (enabled: boolean, remainingRecoveryCodes: number) => void
  onNotify: (msg: string, isError?: boolean) => void
  onDataChanged: () => void
}

interface AccountPreset {
  label: string
  provider_type: string
  imap_host: string
  imap_port: number
  smtp_host: string
  smtp_port: number
  auth_type: 'password' | 'oauth2'
  sensitivity: 'personal' | 'work'
  remote_remove_mode: 'remove_inbox_label' | 'expunge' | 'move_trash'
  hint?: string
}

const ACCOUNT_PRESETS: AccountPreset[] = [
  {
    label: 'Gmail',
    provider_type: 'google',
    imap_host: 'imap.gmail.com',
    imap_port: 993,
    smtp_host: 'smtp.gmail.com',
    smtp_port: 465,
    auth_type: 'oauth2',
    sensitivity: 'personal',
    remote_remove_mode: 'remove_inbox_label',
    hint: '使用 Google OAuth2 授权登录；需先在服务端配置 Google OAuth 凭据并放行下方回调地址。',
  },
  {
    label: 'Outlook',
    provider_type: 'microsoft',
    imap_host: 'outlook.office365.com',
    imap_port: 993,
    smtp_host: 'smtp-mail.outlook.com',
    smtp_port: 587,
    auth_type: 'oauth2',
    sensitivity: 'personal',
    remote_remove_mode: 'expunge',
    hint: '使用 Microsoft 个人账号 OAuth2 授权登录；需先在服务端配置 Microsoft OAuth 凭据。',
  },
  {
    label: '163 邮箱',
    provider_type: '163',
    imap_host: 'imap.163.com',
    imap_port: 993,
    smtp_host: 'smtp.163.com',
    smtp_port: 465,
    auth_type: 'password',
    sensitivity: 'personal',
    remote_remove_mode: 'expunge',
    hint: '需在 163 网页端开启 IMAP/SMTP 服务，密码栏填写 163 客户端授权码（非登录密码）。',
  },
  {
    label: '126 邮箱',
    provider_type: '126',
    imap_host: 'imap.126.com',
    imap_port: 993,
    smtp_host: 'smtp.126.com',
    smtp_port: 465,
    auth_type: 'password',
    sensitivity: 'personal',
    remote_remove_mode: 'expunge',
    hint: '需在 126 网页端开启 IMAP/SMTP 服务，密码栏填写客户端授权码（非登录密码）。',
  },
  {
    label: 'QQ 邮箱',
    provider_type: 'qqmail',
    imap_host: 'imap.qq.com',
    imap_port: 993,
    smtp_host: 'smtp.qq.com',
    smtp_port: 465,
    auth_type: 'password',
    sensitivity: 'personal',
    remote_remove_mode: 'expunge',
    hint: '需在 QQ 邮箱设置中开启 IMAP/SMTP，密码栏填写 16 位授权码。',
  },
  {
    label: 'iCloud',
    provider_type: 'icloud',
    imap_host: 'imap.mail.me.com',
    imap_port: 993,
    smtp_host: 'smtp.mail.me.com',
    smtp_port: 587,
    auth_type: 'password',
    sensitivity: 'personal',
    remote_remove_mode: 'expunge',
    hint: '请登录 appleid.apple.com 生成「App 专用密码」填入密码栏。',
  },
  {
    label: 'Fastmail',
    provider_type: 'fastmail',
    imap_host: 'imap.fastmail.com',
    imap_port: 993,
    smtp_host: 'smtp.fastmail.com',
    smtp_port: 465,
    auth_type: 'password',
    sensitivity: 'personal',
    remote_remove_mode: 'expunge',
    hint: '请在 Fastmail 隐私与安全设置中生成含 IMAP + SMTP 权限的应用密码。',
  },
  {
    label: 'Purelymail',
    provider_type: 'purelymail',
    imap_host: 'imap.purelymail.com',
    imap_port: 993,
    smtp_host: 'smtp.purelymail.com',
    smtp_port: 465,
    auth_type: 'password',
    sensitivity: 'personal',
    remote_remove_mode: 'expunge',
    hint: '支持在「高级设置」中开启域名下任意发件别名。',
  },
  {
    label: '自定义邮箱',
    provider_type: 'generic',
    imap_host: '',
    imap_port: 993,
    smtp_host: '',
    smtp_port: 465,
    auth_type: 'password',
    sensitivity: 'work',
    remote_remove_mode: 'expunge',
    hint: '企业或自建 IMAP/SMTP 邮箱默认按「工作邮箱」隔离保护，禁止 AI 直接外发。',
  },
]

export function SettingsView({
  me,
  reauthExpiresAt,
  onRequestReauth,
  onAllSessionsRevoked,
  onTotpChanged,
  onNotify,
  onDataChanged,
}: SettingsViewProps) {
  const [tab, setTab] = useState<SettingsTab>(() => {
    const parsed = parseRouteHash(window.location.hash)
    return parsed.page === 'settings' ? parsed.tab : 'accounts'
  })

  useEffect(() => {
    const onHash = () => {
      const parsed = parseRouteHash(window.location.hash)
      if (parsed.page === 'settings') {
        setTab(parsed.tab)
      }
    }
    window.addEventListener('hashchange', onHash)
    return () => window.removeEventListener('hashchange', onHash)
  }, [])

  const selectTab = (next: SettingsTab) => {
    setTab(next)
    const nextHash = next === 'accounts' ? '#/settings/accounts' : `#/settings/${next}`
    if (window.location.hash !== nextHash) {
      window.location.hash = nextHash
    }
  }
  const [accounts, setAccounts] = useState<AccountDTO[]>([])
  const [oauthProviders, setOAuthProviders] = useState<Record<string, OAuthProviderReadiness>>({})
  const [rules, setRules] = useState<TriageRuleDTO[]>([])
  const [loading, setLoading] = useState(true)

  // Account form state
  const [editingAccountId, setEditingAccountId] = useState<string | null>(null)
  const [editingAccountHasMessages, setEditingAccountHasMessages] = useState(false)
  const [accFormOpen, setAccFormOpen] = useState(false)
  const [accAdvancedOpen, setAccAdvancedOpen] = useState(false)
  const [accHint, setAccHint] = useState('')
  const [accName, setAccName] = useState('')
  const [accEmail, setAccEmail] = useState('')
  const [accProvider, setAccProvider] = useState('google')
  const [accImapHost, setAccImapHost] = useState('imap.gmail.com')
  const [accImapPort, setAccImapPort] = useState(993)
  const [accSmtpHost, setAccSmtpHost] = useState('smtp.gmail.com')
  const [accSmtpPort, setAccSmtpPort] = useState(465)
  const [accAuthType, setAccAuthType] = useState<'password' | 'oauth2'>('oauth2')
  const [accPassword, setAccPassword] = useState('')
  const [accSensitivity, setAccSensitivity] = useState<'personal' | 'work'>('personal')
  const [accTrigger, setAccTrigger] = useState<'manual' | 'auto'>('manual')
  const [accRemoveMode, setAccRemoveMode] = useState<'remove_inbox_label' | 'expunge' | 'move_trash'>(
    'remove_inbox_label',
  )
  const [accAllowCustomFrom, setAccAllowCustomFrom] = useState(false)
  const [accAllowedDomainsText, setAccAllowedDomainsText] = useState('')
  const [accAppendSentIMAP, setAccAppendSentIMAP] = useState(false)

  // Connection test state
  const [testingConn, setTestingConn] = useState(false)
  const [testingRowId, setTestingRowId] = useState<string | null>(null)
  const [testResult, setTestResult] = useState<AccountTestResponse | null>(null)
  const [copiedRedirect, setCopiedRedirect] = useState(false)

  // Identities modal state
  const [identityModalAccount, setIdentityModalAccount] = useState<AccountDTO | null>(null)
  const [identities, setIdentities] = useState<AccountIdentityDTO[]>([])
  const [editingIdentityId, setEditingIdentityId] = useState<string | null>(null)
  const [idnEmail, setIdnEmail] = useState('')
  const [idnDisplayName, setIdnDisplayName] = useState('')
  const [idnReplyTo, setIdnReplyTo] = useState('')
  const [idnSignature, setIdnSignature] = useState('')
  const [idnIsDefault, setIdnIsDefault] = useState(false)

  // OAuth flow state
  const [oauthModalAccount, setOAuthModalAccount] = useState<AccountDTO | null>(null)
  const [oauthStart, setOAuthStart] = useState<OAuthStartResponse | null>(null)
  const [manualCallbackUrl, setManualCallbackUrl] = useState('')

  // Rule form & dry-run / replay state
  const [editingRuleId, setEditingRuleId] = useState<string | null>(null)
  const [ruleFormOpen, setRuleFormOpen] = useState(false)
  const [ruleName, setRuleName] = useState('')
  const [ruleEnabled, setRuleEnabled] = useState(true)
  const [rulePriority, setRulePriority] = useState(100)
  const [ruleAccountId, setRuleAccountId] = useState('')
  const [ruleMatchFrom, setRuleMatchFrom] = useState('')
  const [ruleMatchTo, setRuleMatchTo] = useState('')
  const [ruleMatchSubject, setRuleMatchSubject] = useState('')
  const [ruleCopyFolder, setRuleCopyFolder] = useState('Collect')
  const [ruleAutoArchive, setRuleAutoArchive] = useState(false)
  const [formDryRunLoading, setFormDryRunLoading] = useState(false)
  const [formDryRunResult, setFormDryRunResult] = useState<RuleDryRunResponse | null>(null)
  const [ruleDryRuns, setRuleDryRuns] = useState<Record<string, RuleDryRunResponse>>({})
  const [dryRunRuleId, setDryRunRuleId] = useState<string | null>(null)
  const [replayingRuleId, setReplayingRuleId] = useState<string | null>(null)

  const refreshAll = useCallback(async () => {
    setLoading(true)
    try {
      const [accRes, ruleRes] = await Promise.all([api.listAccounts(), api.listRules()])
      setAccounts(accRes.accounts)
      setOAuthProviders(accRes.oauth_providers || {})
      setRules(ruleRes.rules)
    } catch (err) {
      onNotify(err instanceof ApiError ? err.message : '加载设置失败', true)
    } finally {
      setLoading(false)
    }
  }, [onNotify])

  useEffect(() => {
    void refreshAll()
  }, [refreshAll])

  const applyPreset = (p: AccountPreset) => {
    setAccProvider(p.provider_type)
    setAccImapHost(p.imap_host)
    setAccImapPort(p.imap_port)
    setAccSmtpHost(p.smtp_host)
    setAccSmtpPort(p.smtp_port)
    setAccAuthType(p.auth_type)
    setAccSensitivity(p.sensitivity)
    setAccRemoveMode(p.remote_remove_mode)
    setAccHint(p.hint || '')
    setTestResult(null)
  }

  const openCreateAccount = () => {
    setEditingAccountId(null)
    setEditingAccountHasMessages(false)
    setAccName('')
    setAccEmail('')
    setAccPassword('')
    setAccTrigger('manual')
    setAccAllowCustomFrom(false)
    setAccAllowedDomainsText('')
    setAccAppendSentIMAP(false)
    setAccAdvancedOpen(false)
    setTestResult(null)
    applyPreset(ACCOUNT_PRESETS[0])
    setAccFormOpen(true)
  }

  const openEditAccount = (a: AccountDTO) => {
    setEditingAccountId(a.id)
    setEditingAccountHasMessages(a.message_count > 0)
    setAccName(a.name)
    setAccEmail(a.email)
    setAccProvider(a.provider_type)
    setAccImapHost(a.imap_host)
    setAccImapPort(a.imap_port || 993)
    setAccSmtpHost(a.smtp_host)
    setAccSmtpPort(a.smtp_port || 465)
    setAccAuthType(a.auth_type)
    setAccPassword('')
    setAccSensitivity(a.sensitivity)
    setAccTrigger(a.archive_trigger)
    setAccRemoveMode(a.remote_remove_mode)
    setAccAllowCustomFrom(Boolean(a.allow_custom_from))
    setAccAllowedDomainsText((a.allowed_from_domains || []).join(', '))
    setAccAppendSentIMAP(Boolean(a.append_sent_imap))
    setAccAdvancedOpen(Boolean(a.allow_custom_from || a.append_sent_imap || a.archive_trigger === 'auto'))
    setAccHint('')
    setTestResult(null)
    setAccFormOpen(true)
  }

  const handleTestFormConnection = async () => {
    setTestingConn(true)
    setTestResult(null)
    try {
      const res = await api.testAccount({
        account_id: editingAccountId || '',
        email: accEmail.trim(),
        provider_type: accProvider,
        imap_host: accImapHost.trim(),
        imap_port: Number(accImapPort) || 993,
        smtp_host: accSmtpHost.trim(),
        smtp_port: Number(accSmtpPort) || 465,
        auth_type: accAuthType,
        password: accPassword,
      })
      setTestResult(res)
      if (res.ok) {
        onNotify(`连接测试通过（收件箱 ${res.imap.messages ?? 0} 封）`)
      } else {
        onNotify(res.imap.error || res.smtp.error || '连接测试未通过，请查看详情', true)
      }
    } catch (err) {
      onNotify(err instanceof ApiError ? err.message : '连接测试失败', true)
    } finally {
      setTestingConn(false)
    }
  }

  const handleTestSavedAccount = async (a: AccountDTO) => {
    setTestingRowId(a.id)
    try {
      const res = await api.testAccount({ account_id: a.id })
      if (res.ok) {
        onNotify(
          `「${a.name}」连接正常：IMAP ${res.imap.latency_ms}ms（收件箱 ${res.imap.messages ?? 0} 封）${
            res.smtp.tested ? ` · SMTP ${res.smtp.latency_ms ?? 0}ms` : ''
          }`,
        )
      } else {
        const parts = []
        if (!res.imap.ok) parts.push(`IMAP: ${res.imap.error || '失败'}`)
        if (res.smtp.tested && !res.smtp.ok) parts.push(`SMTP: ${res.smtp.error || '失败'}`)
        onNotify(`「${a.name}」连接失败：${parts.join('；')}`, true)
      }
    } catch (err) {
      onNotify(err instanceof ApiError ? err.message : '连接测试失败', true)
    } finally {
      setTestingRowId(null)
    }
  }

  const copyRedirectURI = async (uri: string) => {
    try {
      await navigator.clipboard.writeText(uri)
      setCopiedRedirect(true)
      onNotify('已复制回调地址')
      setTimeout(() => setCopiedRedirect(false), 2000)
    } catch {
      onNotify('复制失败，请手动复制', true)
    }
  }

  const submitAccount = async (e: FormEvent) => {
    e.preventDefault()
    const allowedDomains = accAllowedDomainsText
      .split(/[,，\s]+/)
      .map((s) => s.trim())
      .filter(Boolean)
    const payload: Record<string, unknown> = {
      name: accName.trim(),
      email: accEmail.trim(),
      provider_type: accProvider,
      imap_host: accImapHost.trim(),
      imap_port: Number(accImapPort) || 993,
      smtp_host: accSmtpHost.trim(),
      smtp_port: Number(accSmtpPort) || 465,
      auth_type: accAuthType,
      sensitivity: accSensitivity,
      archive_trigger: accTrigger,
      remote_remove_mode: accRemoveMode,
      allow_custom_from: accAllowCustomFrom,
      allowed_from_domains: allowedDomains,
      append_sent_imap: accAppendSentIMAP,
    }
    if (accPassword) {
      payload.password = accPassword
    }
    try {
      if (editingAccountId) {
        await api.updateAccount(editingAccountId, payload)
        onNotify(`已保存账号「${accName.trim()}」`)
      } else {
        await api.createAccount(payload)
        onNotify(`已添加账号「${accName.trim()}」`)
      }
      setAccFormOpen(false)
      setAccPassword('')
      setTestResult(null)
      await refreshAll()
      onDataChanged()
    } catch (err) {
      if (err instanceof ApiError && err.isReauthCancelled) return
      onNotify(err instanceof ApiError ? err.message : '保存账号失败', true)
    }
  }

  const handleDisableAccount = async (a: AccountDTO) => {
    if (
      !window.confirm(
        `确认停用账号「${a.name}」并清除凭据？将立即停止同步并删除密码/授权令牌，本地归档邮件与文件夹不受影响。`,
      )
    ) {
      return
    }
    try {
      await api.disableAccount(a.id)
      onNotify(`已停用「${a.name}」并清除凭据（本地归档已保留）`)
      await refreshAll()
      onDataChanged()
    } catch (err) {
      if (err instanceof ApiError && err.isReauthCancelled) return
      onNotify(err instanceof ApiError ? err.message : '停用账号失败', true)
    }
  }

  const handleDeleteAccount = async (a: AccountDTO) => {
    if (!window.confirm(`确认删除空账号「${a.name}」？`)) {
      return
    }
    try {
      await api.deleteAccount(a.id)
      onNotify(`已删除账号「${a.name}」`)
      await refreshAll()
      onDataChanged()
    } catch (err) {
      if (err instanceof ApiError && err.isReauthCancelled) return
      onNotify(err instanceof ApiError ? err.message : '删除账号失败', true)
    }
  }

  const handleStartOAuth = async (a: AccountDTO) => {
    try {
      const returnBaseUrl = new URL('./', window.location.href).href.replace(/\/+$/, '')
      const res = await api.startOAuth(a.id, undefined, undefined, returnBaseUrl)
      setOAuthModalAccount(a)
      setOAuthStart(res)
      setManualCallbackUrl('')
    } catch (err) {
      onNotify(err instanceof ApiError ? err.message : '发起 OAuth 授权失败', true)
    }
  }

  const submitManualCallback = async (e: FormEvent) => {
    e.preventDefault()
    if (!oauthModalAccount || !manualCallbackUrl.trim()) return
    try {
      await api.manualOAuthCallback(oauthModalAccount.id, manualCallbackUrl.trim())
      onNotify(`账号「${oauthModalAccount.name}」已完成授权绑定`)
      setOAuthModalAccount(null)
      setOAuthStart(null)
      setManualCallbackUrl('')
      await refreshAll()
      onDataChanged()
    } catch (err) {
      onNotify(err instanceof ApiError ? err.message : '回调地址绑定失败', true)
    }
  }

  const openIdentityManager = async (a: AccountDTO) => {
    setIdentityModalAccount(a)
    setEditingIdentityId(null)
    setIdnEmail('')
    setIdnDisplayName('')
    setIdnReplyTo('')
    setIdnSignature('')
    setIdnIsDefault(false)
    try {
      const res = await api.listIdentities(a.id)
      setIdentities(res.identities)
    } catch (err) {
      onNotify(err instanceof ApiError ? err.message : '加载发件身份失败', true)
    }
  }

  const startEditIdentity = (idn: AccountIdentityDTO) => {
    setEditingIdentityId(idn.id)
    setIdnEmail(idn.email)
    setIdnDisplayName(idn.display_name)
    setIdnReplyTo(idn.reply_to)
    setIdnSignature(idn.signature)
    setIdnIsDefault(idn.is_default)
  }

  const resetIdentityForm = () => {
    setEditingIdentityId(null)
    setIdnEmail('')
    setIdnDisplayName('')
    setIdnReplyTo('')
    setIdnSignature('')
    setIdnIsDefault(false)
  }

  const submitIdentity = async (e: FormEvent) => {
    e.preventDefault()
    if (!identityModalAccount) return
    const payload = {
      email: idnEmail.trim(),
      display_name: idnDisplayName.trim(),
      reply_to: idnReplyTo.trim(),
      signature: idnSignature,
      is_default: idnIsDefault,
    }
    try {
      if (editingIdentityId) {
        await api.updateIdentity(identityModalAccount.id, editingIdentityId, payload)
        onNotify(`已更新发件身份「${idnEmail.trim()}」`)
      } else {
        await api.createIdentity(identityModalAccount.id, payload)
        onNotify(`已添加发件身份「${idnEmail.trim()}」`)
      }
      resetIdentityForm()
      const res = await api.listIdentities(identityModalAccount.id)
      setIdentities(res.identities)
      await refreshAll()
      onDataChanged()
    } catch (err) {
      onNotify(err instanceof ApiError ? err.message : '保存发件身份失败', true)
    }
  }

  const handleSetDefaultIdentity = async (idn: AccountIdentityDTO) => {
    if (!identityModalAccount) return
    try {
      await api.updateIdentity(identityModalAccount.id, idn.id, {
        email: idn.email,
        display_name: idn.display_name,
        reply_to: idn.reply_to,
        signature: idn.signature,
        is_default: true,
      })
      onNotify(`已将「${idn.email}」设为默认发件人`)
      const res = await api.listIdentities(identityModalAccount.id)
      setIdentities(res.identities)
      await refreshAll()
      onDataChanged()
    } catch (err) {
      onNotify(err instanceof ApiError ? err.message : '设置默认身份失败', true)
    }
  }

  const handleDeleteIdentity = async (idn: AccountIdentityDTO) => {
    if (!identityModalAccount) return
    if (!window.confirm(`确认删除发件身份「${idn.email}」？`)) return
    try {
      await api.deleteIdentity(identityModalAccount.id, idn.id)
      onNotify(`已删除发件身份「${idn.email}」`)
      const res = await api.listIdentities(identityModalAccount.id)
      setIdentities(res.identities)
      await refreshAll()
      onDataChanged()
    } catch (err) {
      onNotify(err instanceof ApiError ? err.message : '删除发件身份失败', true)
    }
  }

  const openCreateRule = () => {
    setEditingRuleId(null)
    setRuleName('')
    setRuleEnabled(true)
    setRulePriority(100)
    setRuleAccountId('')
    setRuleMatchFrom('')
    setRuleMatchTo('')
    setRuleMatchSubject('')
    setRuleCopyFolder('Collect')
    setRuleAutoArchive(false)
    setFormDryRunResult(null)
    setRuleFormOpen(true)
  }

  const openEditRule = (r: TriageRuleDTO) => {
    setEditingRuleId(r.id)
    setRuleName(r.name)
    setRuleEnabled(r.enabled)
    setRulePriority(r.priority)
    setRuleAccountId(r.account_id)
    setRuleMatchFrom(r.match_from)
    setRuleMatchTo(r.match_to)
    setRuleMatchSubject(r.match_subject)
    setRuleCopyFolder(r.action_copy_folder_path)
    setRuleAutoArchive(r.action_auto_archive)
    setFormDryRunResult(null)
    setRuleFormOpen(true)
  }

  const handleDryRunRuleForm = async () => {
    setFormDryRunLoading(true)
    setFormDryRunResult(null)
    try {
      const res = await api.dryRunRule({
        account_id: ruleAccountId,
        match_from: ruleMatchFrom.trim(),
        match_to: ruleMatchTo.trim(),
        match_subject: ruleMatchSubject.trim(),
        days: 30,
        sample_limit: 8,
      })
      setFormDryRunResult(res)
    } catch (err) {
      onNotify(err instanceof ApiError ? err.message : '试跑预览失败', true)
    } finally {
      setFormDryRunLoading(false)
    }
  }

  const handleDryRunSavedRule = async (r: TriageRuleDTO) => {
    setDryRunRuleId(r.id)
    try {
      const res = await api.dryRunRule({ days: 30, sample_limit: 8 }, r.id)
      setRuleDryRuns((prev) => ({ ...prev, [r.id]: res }))
    } catch (err) {
      onNotify(err instanceof ApiError ? err.message : '试跑预览失败', true)
    } finally {
      setDryRunRuleId(null)
    }
  }

  const handleReplaySavedRule = async (r: TriageRuleDTO) => {
    const targetDesc = r.action_copy_folder_path ? `复制到「${r.action_copy_folder_path}」` : '执行动作'
    if (
      !window.confirm(
        `确认对近 30 天内命中「${r.name}」的历史邮件补跑规则（${targetDesc}，已归类邮件自动跳过，且安全跳过自动移出线上）？`,
      )
    ) {
      return
    }
    setReplayingRuleId(r.id)
    try {
      const res = await api.replayRule(r.id, {
        days: 30,
        limit: 200,
        apply_auto_archive: false,
        emit_webhooks: true,
      })
      onNotify(
        `回补完成：命中 ${res.matched_count} 封，处理成功 ${res.applied_count} 封，失败 ${res.failed_count} 封（新增归类 ${res.copied_count} 封，已在文件夹 ${res.already_linked} 封${
          res.webhooks_enqueued > 0 ? `，触发推送 ${res.webhooks_enqueued} 条` : ''
        }）`,
      )
      onDataChanged()
    } catch (err) {
      onNotify(err instanceof ApiError ? err.message : '历史回补失败', true)
    } finally {
      setReplayingRuleId(null)
    }
  }

  const submitRule = async (e: FormEvent) => {
    e.preventDefault()
    const payload = {
      name: ruleName.trim(),
      enabled: ruleEnabled,
      priority: Number(rulePriority) || 100,
      account_id: ruleAccountId,
      match_from: ruleMatchFrom.trim(),
      match_to: ruleMatchTo.trim(),
      match_subject: ruleMatchSubject.trim(),
      action_copy_folder_path: ruleCopyFolder.trim(),
      action_auto_archive: ruleAutoArchive,
    }
    try {
      if (editingRuleId) {
        await api.updateRule(editingRuleId, payload)
        onNotify(`已更新规则「${ruleName.trim()}」`)
      } else {
        await api.createRule(payload)
        onNotify(`已创建规则「${ruleName.trim()}」`)
      }
      setRuleFormOpen(false)
      await refreshAll()
    } catch (err) {
      onNotify(err instanceof ApiError ? err.message : '保存规则失败', true)
    }
  }

  const handleDeleteRule = async (r: TriageRuleDTO) => {
    if (!window.confirm(`确认删除规则「${r.name}」？`)) return
    try {
      await api.deleteRule(r.id)
      onNotify(`已删除规则「${r.name}」`)
      await refreshAll()
    } catch (err) {
      onNotify(err instanceof ApiError ? err.message : '删除规则失败', true)
    }
  }

  const activeOAuthKey = accProvider === 'microsoft' ? 'microsoft' : 'google'
  const activeOAuthReadiness = oauthProviders[activeOAuthKey]

  return (
    <div className="h-full overflow-y-auto bg-ds-canvas">
      <div className="max-w-5xl mx-auto px-6 py-6">
        <div className="flex items-center justify-between gap-4 flex-wrap mb-5">
          <div>
            <h1 className="text-lg font-semibold text-ds-ink">设置</h1>
            <p className="mt-0.5 text-xs text-ds-ink-secondary">
              密码与授权令牌均加密保存，敏感安全变更受 10 分钟复验窗保护。
            </p>
          </div>
          <div className="inline-flex flex-wrap bg-ds-surface border border-ds-border-strong rounded-[var(--ds-radius-md)] p-1 gap-0.5">
            <button
              type="button"
              onClick={() => selectTab('accounts')}
              className={`px-3 py-1.5 text-xs font-medium rounded-[var(--ds-radius-xs)] cursor-pointer tabular-nums ${
                tab === 'accounts' ? 'bg-ds-brand-fill text-ds-on-fill' : 'text-ds-ink-secondary hover:text-ds-ink'
              }`}
            >
              邮箱账号 ({accounts.length})
            </button>
            <button
              type="button"
              onClick={() => selectTab('rules')}
              className={`px-3 py-1.5 text-xs font-medium rounded-[var(--ds-radius-xs)] cursor-pointer tabular-nums ${
                tab === 'rules' ? 'bg-ds-brand-fill text-ds-on-fill' : 'text-ds-ink-secondary hover:text-ds-ink'
              }`}
            >
              分拣规则 ({rules.length})
            </button>
            <button
              type="button"
              onClick={() => selectTab('webhooks')}
              className={`px-3 py-1.5 text-xs font-medium rounded-[var(--ds-radius-xs)] cursor-pointer ${
                tab === 'webhooks' ? 'bg-ds-brand-fill text-ds-on-fill' : 'text-ds-ink-secondary hover:text-ds-ink'
              }`}
            >
              事件推送
            </button>
            <button
              type="button"
              data-testid="settings-tab-security"
              onClick={() => selectTab('security')}
              className={`px-3 py-1.5 text-xs font-medium rounded-[var(--ds-radius-xs)] cursor-pointer ${
                tab === 'security' ? 'bg-ds-brand-fill text-ds-on-fill' : 'text-ds-ink-secondary hover:text-ds-ink'
              }`}
            >
              安全与令牌
            </button>
          </div>
        </div>

        {/* Appearance / Theme Preference Bar */}
        <div
          data-testid="settings-appearance-card"
          className="mb-5 bg-ds-surface border border-ds-border rounded-[var(--ds-radius-lg)] px-4 py-3 flex items-center justify-between gap-4 flex-wrap"
        >
          <div className="min-w-0">
            <h2 className="text-sm font-semibold text-ds-ink">显示与外观</h2>
            <p className="text-xs text-ds-ink-secondary mt-0.5">
              支持跟随系统、浅色与柔和炭黑深色切换（本机生效）；HTML 邮件正文固定保留独立浅色阅读纸以确保可读性。
            </p>
          </div>
          <ThemeToggle />
        </div>

        {loading ? (
          <div className="text-sm text-ds-ink-secondary py-12 text-center">加载中...</div>
        ) : tab === 'accounts' ? (
          <div className="space-y-4">
            <div className="flex justify-end">
              <button
                type="button"
                onClick={openCreateAccount}
                className="inline-flex items-center gap-1.5 px-3 py-2 text-xs font-medium text-ds-on-fill bg-ds-brand-fill hover:bg-ds-brand-hover rounded-[var(--ds-radius-sm)] cursor-pointer"
              >
                <Plus className="w-4 h-4" />
                添加邮箱
              </button>
            </div>

            {accFormOpen && (
              <form
                onSubmit={submitAccount}
                className="bg-ds-surface border border-ds-border rounded-[var(--ds-radius-lg)] p-5 space-y-4"
              >
                <div className="flex items-center justify-between gap-2 flex-wrap">
                  <h2 className="text-sm font-semibold text-ds-ink">
                    {editingAccountId ? '编辑邮箱账号' : '添加邮箱账号'}
                  </h2>
                  {!editingAccountId && (
                    <div className="flex flex-wrap gap-1.5">
                      {ACCOUNT_PRESETS.map((p) => (
                        <button
                          key={p.label}
                          type="button"
                          onClick={() => applyPreset(p)}
                          className={`px-2 py-1 text-[11px] rounded-[var(--ds-radius-xs)] border cursor-pointer transition-colors ${
                            accProvider === p.provider_type
                              ? 'bg-ds-brand-soft text-ds-brand border-ds-brand/30 font-medium'
                              : 'bg-ds-subtle text-ds-ink-secondary border-ds-border hover:bg-ds-brand-soft hover:text-ds-brand'
                          }`}
                        >
                          {p.label}
                        </button>
                      ))}
                    </div>
                  )}
                </div>

                {accHint && (
                  <p className="text-xs text-ds-ink-secondary bg-ds-subtle px-3 py-2 rounded-[var(--ds-radius-sm)]">{accHint}</p>
                )}

                <div className="grid grid-cols-1 sm:grid-cols-3 gap-3">
                  <div>
                    <label className="block text-xs font-medium text-ds-ink-secondary mb-1">显示名称</label>
                    <input
                      required
                      value={accName}
                      onChange={(e) => setAccName(e.target.value)}
                      placeholder="如 个人邮箱 / 工作邮箱"
                      className="w-full px-2.5 py-1.5 text-sm bg-ds-surface text-ds-ink placeholder:text-ds-ink-tertiary border border-ds-border-strong rounded-[var(--ds-radius-sm)]"
                    />
                  </div>
                  <div>
                    <label className="block text-xs font-medium text-ds-ink-secondary mb-1">
                      邮箱地址 {editingAccountHasMessages ? '（已有归档不可改）' : ''}
                    </label>
                    <input
                      required
                      type="email"
                      disabled={editingAccountHasMessages}
                      value={accEmail}
                      onChange={(e) => setAccEmail(e.target.value)}
                      placeholder="owner@example.com"
                      className="w-full px-2.5 py-1.5 text-sm bg-ds-surface text-ds-ink placeholder:text-ds-ink-tertiary border border-ds-border-strong rounded-[var(--ds-radius-sm)] disabled:bg-ds-subtle disabled:text-ds-ink-tertiary"
                    />
                  </div>
                  <div>
                    <label className="block text-xs font-medium text-ds-ink-secondary mb-1">登录方式</label>
                    <select
                      value={accAuthType}
                      onChange={(e) => setAccAuthType(e.target.value as 'password' | 'oauth2')}
                      className="w-full px-2.5 py-1.5 text-sm bg-ds-surface text-ds-ink border border-ds-border-strong rounded-[var(--ds-radius-sm)]"
                    >
                      <option value="oauth2">OAuth2 授权（Gmail / Outlook）</option>
                      <option value="password">密码 / 应用授权码</option>
                    </select>
                  </div>
                </div>

                <div className="grid grid-cols-2 sm:grid-cols-4 gap-3">
                  <div className="col-span-2 sm:col-span-1">
                    <label className="block text-xs font-medium text-ds-ink-secondary mb-1">
                      IMAP 服务器 {editingAccountHasMessages ? '（锁定）' : ''}
                    </label>
                    <input
                      required
                      disabled={editingAccountHasMessages}
                      value={accImapHost}
                      onChange={(e) => setAccImapHost(e.target.value)}
                      className="w-full px-2.5 py-1.5 text-sm bg-ds-surface text-ds-ink border border-ds-border-strong rounded-[var(--ds-radius-sm)] font-mono disabled:bg-ds-subtle disabled:text-ds-ink-tertiary"
                    />
                  </div>
                  <div>
                    <label className="block text-xs font-medium text-ds-ink-secondary mb-1">IMAP 端口</label>
                    <input
                      type="number"
                      value={accImapPort}
                      onChange={(e) => setAccImapPort(Number(e.target.value))}
                      className="w-full px-2.5 py-1.5 text-sm bg-ds-surface text-ds-ink border border-ds-border-strong rounded-[var(--ds-radius-sm)] tabular-nums"
                    />
                  </div>
                  <div className="col-span-2 sm:col-span-1">
                    <label className="block text-xs font-medium text-ds-ink-secondary mb-1">SMTP 服务器</label>
                    <input
                      value={accSmtpHost}
                      onChange={(e) => setAccSmtpHost(e.target.value)}
                      className="w-full px-2.5 py-1.5 text-sm bg-ds-surface text-ds-ink border border-ds-border-strong rounded-[var(--ds-radius-sm)] font-mono"
                    />
                  </div>
                  <div>
                    <label className="block text-xs font-medium text-ds-ink-secondary mb-1">SMTP 端口</label>
                    <input
                      type="number"
                      value={accSmtpPort}
                      onChange={(e) => setAccSmtpPort(Number(e.target.value))}
                      className="w-full px-2.5 py-1.5 text-sm bg-ds-surface text-ds-ink border border-ds-border-strong rounded-[var(--ds-radius-sm)] tabular-nums"
                    />
                  </div>
                </div>

                <div className="grid grid-cols-1 sm:grid-cols-2 gap-3">
                  <div>
                    <label className="block text-xs font-medium text-ds-ink-secondary mb-1">邮箱类型</label>
                    <select
                      value={accSensitivity}
                      onChange={(e) => setAccSensitivity(e.target.value as 'personal' | 'work')}
                      className="w-full px-2.5 py-1.5 text-sm bg-ds-surface text-ds-ink border border-ds-border-strong rounded-[var(--ds-radius-sm)]"
                    >
                      <option value="personal">个人邮箱</option>
                      <option value="work">工作邮箱（禁止 AI 直发、推送默认脱敏）</option>
                    </select>
                  </div>
                  {accAuthType === 'password' && (
                    <div>
                      <label className="block text-xs font-medium text-ds-ink-secondary mb-1">
                        密码 / 应用授权码 {editingAccountId ? '（留空保持不变）' : ''}
                      </label>
                      <input
                        type="password"
                        value={accPassword}
                        onChange={(e) => setAccPassword(e.target.value)}
                        placeholder="输入密码或授权码"
                        className="w-full px-2.5 py-1.5 text-sm bg-ds-surface text-ds-ink placeholder:text-ds-ink-tertiary border border-ds-border-strong rounded-[var(--ds-radius-sm)]"
                      />
                    </div>
                  )}
                </div>

                {accAuthType === 'oauth2' && activeOAuthReadiness && (
                  <div className="pt-3 border-t border-ds-border space-y-2 text-xs">
                    <div className="flex items-center gap-2 flex-wrap">
                      <span className="font-medium text-ds-ink">
                        {activeOAuthKey === 'microsoft' ? 'Microsoft' : 'Google'} OAuth 配置状态：
                      </span>
                      {activeOAuthReadiness.configured ? (
                        <span className="inline-flex items-center gap-1 text-ds-success font-medium">
                          <CheckCircle2 className="w-3.5 h-3.5" />
                          服务端已就绪（保存后点击「OAuth 授权」完成绑定）
                        </span>
                      ) : (
                        <span className="text-ds-warning">
                          服务端尚未配置{' '}
                          <code className="font-mono">
                            {activeOAuthKey === 'microsoft'
                              ? 'LETTERROOST_MICROSOFT_CLIENT_ID'
                              : 'LETTERROOST_GOOGLE_CLIENT_ID'}
                          </code>
                        </span>
                      )}
                    </div>
                    {activeOAuthReadiness.redirect_uri && (
                      <div className="flex items-center gap-2">
                        <span className="text-ds-ink-secondary shrink-0">回调地址：</span>
                        <code className="flex-1 min-w-0 px-2 py-1 bg-ds-subtle rounded-[var(--ds-radius-xs)] text-[11px] font-mono text-ds-ink truncate">
                          {activeOAuthReadiness.redirect_uri}
                        </code>
                        <button
                          type="button"
                          onClick={() => void copyRedirectURI(activeOAuthReadiness.redirect_uri)}
                          className="inline-flex items-center gap-1 px-2 py-1 text-[11px] font-medium text-ds-brand hover:bg-ds-brand-soft rounded-[var(--ds-radius-xs)] cursor-pointer shrink-0"
                        >
                          {copiedRedirect ? <Check className="w-3 h-3" /> : <Copy className="w-3 h-3" />}
                          {copiedRedirect ? '已复制' : '复制'}
                        </button>
                      </div>
                    )}
                  </div>
                )}

                {/* Collapsible Advanced Settings */}
                <div className="pt-2 border-t border-ds-border">
                  <button
                    type="button"
                    onClick={() => setAccAdvancedOpen((v) => !v)}
                    className="inline-flex items-center gap-1 text-xs font-medium text-ds-ink-secondary hover:text-ds-ink cursor-pointer"
                  >
                    {accAdvancedOpen ? <ChevronDown className="w-3.5 h-3.5" /> : <ChevronRight className="w-3.5 h-3.5" />}
                    高级设置（归档移出策略与动态发件别名）
                  </button>

                  {accAdvancedOpen && (
                    <div className="mt-3 space-y-3">
                      <div className="grid grid-cols-1 sm:grid-cols-2 gap-3">
                        <div>
                          <label className="block text-xs font-medium text-ds-ink-secondary mb-1">线上收件箱处理方式</label>
                          <select
                            value={accTrigger}
                            onChange={(e) => setAccTrigger(e.target.value as 'manual' | 'auto')}
                            className="w-full px-2.5 py-1.5 text-xs bg-ds-surface text-ds-ink border border-ds-border-strong rounded-[var(--ds-radius-sm)]"
                          >
                            <option value="manual">保留在线上，按需手动移出（推荐）</option>
                            <option value="auto">本地归档后自动移出线上收件箱</option>
                          </select>
                        </div>
                        <div>
                          <label className="block text-xs font-medium text-ds-ink-secondary mb-1">移出线上时的操作</label>
                          <select
                            value={accRemoveMode}
                            onChange={(e) =>
                              setAccRemoveMode(e.target.value as 'remove_inbox_label' | 'expunge' | 'move_trash')
                            }
                            className="w-full px-2.5 py-1.5 text-xs bg-ds-surface text-ds-ink border border-ds-border-strong rounded-[var(--ds-radius-sm)]"
                          >
                            <option value="remove_inbox_label">仅移出收件箱（保留在 Gmail 全部邮件）</option>
                            <option value="expunge">归档后从线上收件箱删除</option>
                            <option value="move_trash">移动至废纸篓</option>
                          </select>
                        </div>
                      </div>

                      <div className="flex flex-wrap items-center gap-5">
                        <label className="inline-flex items-center gap-2 text-xs text-ds-ink cursor-pointer">
                          <input
                            type="checkbox"
                            checked={accAllowCustomFrom}
                            onChange={(e) => setAccAllowCustomFrom(e.target.checked)}
                            className="rounded border-ds-border-strong accent-[var(--ds-brand-fill)]"
                          />
                          允许使用域名下任意发件别名
                        </label>
                        <label className="inline-flex items-center gap-2 text-xs text-ds-ink cursor-pointer">
                          <input
                            type="checkbox"
                            checked={accAppendSentIMAP}
                            onChange={(e) => setAccAppendSentIMAP(e.target.checked)}
                            className="rounded border-ds-border-strong accent-[var(--ds-brand-fill)]"
                          />
                          发信后同步一份到远端「已发送」
                        </label>
                      </div>

                      {accAllowCustomFrom && (
                        <div>
                          <label className="block text-xs font-medium text-ds-ink-secondary mb-1">
                            允许的发件域名（逗号分隔）
                          </label>
                          <input
                            type="text"
                            value={accAllowedDomainsText}
                            onChange={(e) => setAccAllowedDomainsText(e.target.value)}
                            placeholder="如 example.org"
                            className="w-full max-w-md px-2.5 py-1.5 text-xs font-mono bg-ds-surface text-ds-ink placeholder:text-ds-ink-tertiary border border-ds-border-strong rounded-[var(--ds-radius-sm)]"
                          />
                        </div>
                      )}
                    </div>
                  )}
                </div>

                {testResult && (
                  <div
                    className={`px-3 py-2 rounded-[var(--ds-radius-md)] text-xs border tabular-nums ${
                      testResult.ok
                        ? 'bg-ds-success-soft border-ds-success/25 text-ds-success'
                        : 'bg-ds-danger-soft border-ds-danger/25 text-ds-danger'
                    }`}
                  >
                    <div>
                      IMAP：{testResult.imap.ok ? `连接正常（${testResult.imap.latency_ms}ms，收件箱 ${testResult.imap.messages ?? 0} 封）` : `失败 — ${testResult.imap.error}`}
                    </div>
                    {testResult.smtp.tested && (
                      <div className="mt-0.5">
                        SMTP：{testResult.smtp.ok ? `连接正常（${testResult.smtp.latency_ms ?? 0}ms）` : `失败 — ${testResult.smtp.error}`}
                      </div>
                    )}
                  </div>
                )}

                <div className="flex items-center justify-between gap-2 pt-2 border-t border-ds-border flex-wrap">
                  <button
                    type="button"
                    disabled={testingConn || !accImapHost.trim() || (accAuthType === 'oauth2' && !editingAccountId)}
                    onClick={() => void handleTestFormConnection()}
                    className="inline-flex items-center gap-1.5 px-3 py-1.5 text-xs font-medium text-ds-brand bg-ds-brand-soft hover:bg-ds-subtle border border-ds-brand/30 rounded-[var(--ds-radius-sm)] disabled:opacity-50 cursor-pointer"
                  >
                    {testingConn ? <Loader2 className="w-3.5 h-3.5 animate-spin" /> : <CheckCircle2 className="w-3.5 h-3.5" />}
                    {testingConn ? '测试连接中...' : '测试连接'}
                  </button>
                  <div className="flex items-center gap-2">
                    <button
                      type="button"
                      onClick={() => {
                        setAccFormOpen(false)
                        setTestResult(null)
                      }}
                      className="px-3 py-1.5 text-xs font-medium text-ds-ink bg-ds-surface border border-ds-border-strong rounded-[var(--ds-radius-sm)] hover:bg-ds-subtle cursor-pointer"
                    >
                      取消
                    </button>
                    <button
                      type="submit"
                      className="px-4 py-1.5 text-xs font-medium text-ds-on-fill bg-ds-brand-fill hover:bg-ds-brand-hover rounded-[var(--ds-radius-sm)] cursor-pointer"
                    >
                      保存账号
                    </button>
                  </div>
                </div>
              </form>
            )}

            {/* Flat Account List Surface */}
            <div className="bg-ds-surface border border-ds-border rounded-[var(--ds-radius-lg)] divide-y divide-ds-border">
              {accounts.length === 0 ? (
                <div className="p-8 text-center text-xs text-ds-ink-secondary">
                  尚未配置邮箱账号，点击右上角「添加邮箱」即可开始同步归档。
                </div>
              ) : (
                accounts.map((a) => {
                  const lamp = syncLampClass(a.sync_status)
                  return (
                    <div
                      key={a.id}
                      className="p-4 flex flex-col sm:flex-row sm:items-center justify-between gap-4"
                    >
                      <div className="min-w-0 space-y-1">
                        <div className="flex items-center gap-2 flex-wrap">
                          <span className={`w-2.5 h-2.5 rounded-full ${lamp.dot}`} title={lamp.label} />
                          <span className="text-sm font-semibold text-ds-ink">{a.name}</span>
                          <span className="text-xs text-ds-ink-secondary">{a.email || '(未填邮箱)'}</span>
                          {a.sensitivity === 'work' && (
                            <span className="px-1.5 py-0.5 text-[10px] font-medium bg-ds-danger-soft text-ds-danger border border-ds-danger/25 rounded-[var(--ds-radius-xs)]">
                              工作邮箱
                            </span>
                          )}
                          {a.allow_custom_from && (
                            <span className="px-1.5 py-0.5 text-[10px] bg-ds-success-soft text-ds-success border border-ds-success/25 rounded-[var(--ds-radius-xs)]">
                              动态别名
                            </span>
                          )}
                        </div>

                        <div className="text-xs text-ds-ink-secondary flex items-center flex-wrap gap-x-3 gap-y-1">
                          <span>
                            {a.auth_type === 'oauth2' ? (
                              a.oauth_connected ? (
                                <span className="inline-flex items-center gap-1 text-ds-success font-medium">
                                  <CheckCircle2 className="w-3.5 h-3.5" />
                                  已授权
                                </span>
                              ) : (
                                <span className="text-ds-warning">待授权</span>
                              )
                            ) : a.has_credentials ? (
                              <span className="text-ds-success">凭据已保存</span>
                            ) : (
                              <span className="text-ds-warning">未填密码</span>
                            )}
                          </span>
                          <span>{remoteRemoveModeLabel(a.remote_remove_mode)}</span>
                          {a.last_sync_at && (
                            <span className="tabular-nums">上次同步：{formatFullDateTime(a.last_sync_at)}</span>
                          )}
                          {(a.skipped_count ?? 0) > 0 && (
                            <span className="text-ds-danger tabular-nums">服务启动后已跳过 {a.skipped_count} 封异常邮件</span>
                          )}
                          {a.message_count > 0 && (
                            <span className="tabular-nums">已归档 {a.message_count} 封</span>
                          )}
                        </div>

                        {a.last_error && (
                          <div className="inline-flex items-center gap-1.5 text-xs text-ds-danger bg-ds-danger-soft border border-ds-danger/25 rounded-[var(--ds-radius-xs)] px-2 py-1 mt-1">
                            <ShieldAlert className="w-3.5 h-3.5 shrink-0" />
                            <span className="break-all">{a.last_error}</span>
                          </div>
                        )}
                      </div>

                      <div className="flex items-center gap-1.5 shrink-0 flex-wrap">
                        {a.auth_type === 'oauth2' && (
                          <button
                            type="button"
                            onClick={() => handleStartOAuth(a)}
                            className="inline-flex items-center gap-1 px-2.5 py-1.5 text-xs font-medium text-ds-brand bg-ds-brand-soft hover:bg-ds-subtle border border-ds-brand/30 rounded-[var(--ds-radius-sm)] cursor-pointer"
                          >
                            <KeyRound className="w-3.5 h-3.5" />
                            OAuth 授权
                          </button>
                        )}
                        {a.has_credentials && a.sync_status !== 'disabled' && (
                          <button
                            type="button"
                            disabled={testingRowId === a.id}
                            onClick={() => void handleTestSavedAccount(a)}
                            className="inline-flex items-center gap-1 px-2.5 py-1.5 text-xs text-ds-ink bg-ds-surface border border-ds-border-strong hover:bg-ds-subtle rounded-[var(--ds-radius-sm)] cursor-pointer disabled:opacity-50"
                          >
                            {testingRowId === a.id ? <Loader2 className="w-3.5 h-3.5 animate-spin" /> : <CheckCircle2 className="w-3.5 h-3.5" />}
                            测试连接
                          </button>
                        )}
                        <button
                          type="button"
                          onClick={async () => {
                            await api.syncAccount(a.id)
                            onNotify(`已触发「${a.name}」立即同步`)
                          }}
                          className="inline-flex items-center gap-1 px-2.5 py-1.5 text-xs text-ds-ink bg-ds-surface border border-ds-border-strong hover:bg-ds-subtle rounded-[var(--ds-radius-sm)] cursor-pointer"
                        >
                          <RefreshCw className="w-3.5 h-3.5" />
                          同步
                        </button>
                        <button
                          type="button"
                          onClick={() => void openIdentityManager(a)}
                          className="inline-flex items-center gap-1 px-2.5 py-1.5 text-xs text-ds-ink bg-ds-surface border border-ds-border-strong hover:bg-ds-subtle rounded-[var(--ds-radius-sm)] cursor-pointer tabular-nums"
                        >
                          <AtSign className="w-3.5 h-3.5 text-ds-brand" />
                          发件身份 ({a.identities?.length ?? 0})
                        </button>
                        <button
                          type="button"
                          onClick={() => openEditAccount(a)}
                          className="px-2.5 py-1.5 text-xs text-ds-ink bg-ds-surface border border-ds-border-strong hover:bg-ds-subtle rounded-[var(--ds-radius-sm)] cursor-pointer"
                        >
                          编辑
                        </button>
                        {(a.has_credentials || a.sync_status !== 'disabled') && (
                          <button
                            type="button"
                            onClick={() => handleDisableAccount(a)}
                            className="inline-flex items-center gap-1 px-2 py-1.5 text-xs text-ds-warning hover:bg-ds-warning-soft rounded-[var(--ds-radius-sm)] cursor-pointer"
                            title="停止同步并清除凭据，保留本地归档"
                          >
                            <Ban className="w-3.5 h-3.5" />
                            停用
                          </button>
                        )}
                        {a.message_count === 0 && (
                          <button
                            type="button"
                            onClick={() => handleDeleteAccount(a)}
                            className="p-1.5 text-ds-ink-secondary hover:text-ds-danger hover:bg-ds-danger-soft rounded-[var(--ds-radius-sm)] cursor-pointer"
                            title="删除空账号"
                          >
                            <Trash2 className="w-4 h-4" />
                          </button>
                        )}
                      </div>
                    </div>
                  )
                })
              )}
            </div>
          </div>
        ) : tab === 'webhooks' ? (
          <WebhookSettingsPanel accounts={accounts} onNotify={onNotify} />
        ) : tab === 'security' ? (
          <SecurityTokensPanel
            me={me}
            reauthExpiresAt={reauthExpiresAt}
            accounts={accounts}
            onRequestReauth={onRequestReauth}
            onAllSessionsRevoked={onAllSessionsRevoked}
            onTotpChanged={onTotpChanged}
            onNotify={onNotify}
          />
        ) : (
          /* Triage Rules Tab */
          <div className="space-y-4">
            <div className="flex items-center justify-between gap-3">
              <p className="text-xs text-ds-ink-secondary">
                新邮件到达时自动归入文件夹；也支持先试跑预览或一键回补近 30 天历史邮件。
              </p>
              <button
                type="button"
                onClick={openCreateRule}
                className="inline-flex items-center gap-1.5 px-3 py-2 text-xs font-medium text-ds-on-fill bg-ds-brand-fill hover:bg-ds-brand-hover rounded-[var(--ds-radius-sm)] cursor-pointer shrink-0"
              >
                <Plus className="w-4 h-4" />
                新建规则
              </button>
            </div>

            {ruleFormOpen && (
              <form
                onSubmit={submitRule}
                className="bg-ds-surface border border-ds-border rounded-[var(--ds-radius-lg)] p-5 space-y-4"
              >
                <h2 className="text-sm font-semibold text-ds-ink">
                  {editingRuleId ? '编辑分拣规则' : '新建分拣规则'}
                </h2>

                <div className="grid grid-cols-1 sm:grid-cols-3 gap-3">
                  <div>
                    <label className="block text-xs font-medium text-ds-ink-secondary mb-1">规则名称</label>
                    <input
                      required
                      value={ruleName}
                      onChange={(e) => setRuleName(e.target.value)}
                      placeholder="如：发票自动归入财务夹"
                      className="w-full px-2.5 py-1.5 text-sm bg-ds-surface text-ds-ink placeholder:text-ds-ink-tertiary border border-ds-border-strong rounded-[var(--ds-radius-sm)]"
                    />
                  </div>
                  <div>
                    <label className="block text-xs font-medium text-ds-ink-secondary mb-1">适用邮箱</label>
                    <select
                      value={ruleAccountId}
                      onChange={(e) => setRuleAccountId(e.target.value)}
                      className="w-full px-2.5 py-1.5 text-sm bg-ds-surface text-ds-ink border border-ds-border-strong rounded-[var(--ds-radius-sm)]"
                    >
                      <option value="">全部邮箱</option>
                      {accounts.map((a) => (
                        <option key={a.id} value={a.id}>
                          {a.name}
                        </option>
                      ))}
                    </select>
                  </div>
                  <div>
                    <label className="block text-xs font-medium text-ds-ink-secondary mb-1">优先级（越小越先执行）</label>
                    <input
                      type="number"
                      value={rulePriority}
                      onChange={(e) => setRulePriority(Number(e.target.value))}
                      className="w-full px-2.5 py-1.5 text-sm bg-ds-surface text-ds-ink border border-ds-border-strong rounded-[var(--ds-radius-sm)] tabular-nums"
                    />
                  </div>
                </div>

                <div className="grid grid-cols-1 sm:grid-cols-3 gap-3">
                  <div>
                    <label className="block text-xs font-medium text-ds-ink-secondary mb-1">发件人包含</label>
                    <input
                      value={ruleMatchFrom}
                      onChange={(e) => setRuleMatchFrom(e.target.value)}
                      placeholder="如 billing@example.com"
                      className="w-full px-2.5 py-1.5 text-sm bg-ds-surface text-ds-ink placeholder:text-ds-ink-tertiary border border-ds-border-strong rounded-[var(--ds-radius-sm)]"
                    />
                  </div>
                  <div>
                    <label className="block text-xs font-medium text-ds-ink-secondary mb-1">收件人或别名包含</label>
                    <input
                      value={ruleMatchTo}
                      onChange={(e) => setRuleMatchTo(e.target.value)}
                      placeholder="如 finance@example.org"
                      className="w-full px-2.5 py-1.5 text-sm bg-ds-surface text-ds-ink placeholder:text-ds-ink-tertiary border border-ds-border-strong rounded-[var(--ds-radius-sm)]"
                    />
                  </div>
                  <div>
                    <label className="block text-xs font-medium text-ds-ink-secondary mb-1">主题包含</label>
                    <input
                      value={ruleMatchSubject}
                      onChange={(e) => setRuleMatchSubject(e.target.value)}
                      placeholder="如 电子发票"
                      className="w-full px-2.5 py-1.5 text-sm bg-ds-surface text-ds-ink placeholder:text-ds-ink-tertiary border border-ds-border-strong rounded-[var(--ds-radius-sm)]"
                    />
                  </div>
                </div>

                <div className="grid grid-cols-1 sm:grid-cols-2 gap-3 items-end">
                  <div>
                    <label className="block text-xs font-medium text-ds-ink-secondary mb-1">复制到文件夹</label>
                    <input
                      value={ruleCopyFolder}
                      onChange={(e) => setRuleCopyFolder(e.target.value)}
                      placeholder="如 Collect 或 Finance/Invoices"
                      className="w-full px-2.5 py-1.5 text-sm bg-ds-surface text-ds-ink placeholder:text-ds-ink-tertiary border border-ds-border-strong rounded-[var(--ds-radius-sm)]"
                    />
                  </div>
                  <div className="flex items-center gap-5 pb-1.5 flex-wrap">
                    <label className="inline-flex items-center gap-2 text-xs text-ds-ink cursor-pointer">
                      <input
                        type="checkbox"
                        checked={ruleAutoArchive}
                        onChange={(e) => setRuleAutoArchive(e.target.checked)}
                        className="rounded border-ds-border-strong accent-[var(--ds-brand-fill)]"
                      />
                      命中后自动移出线上收件箱
                    </label>
                    <label className="inline-flex items-center gap-2 text-xs text-ds-ink cursor-pointer">
                      <input
                        type="checkbox"
                        checked={ruleEnabled}
                        onChange={(e) => setRuleEnabled(e.target.checked)}
                        className="rounded border-ds-border-strong accent-[var(--ds-brand-fill)]"
                      />
                      启用规则
                    </label>
                  </div>
                </div>

                {formDryRunResult && (
                  <div className="p-3 bg-ds-subtle rounded-[var(--ds-radius-md)] text-xs space-y-1.5">
                    <div className="font-medium text-ds-ink tabular-nums">
                      近 {formDryRunResult.days} 天试跑结果：扫描 {formDryRunResult.total_scanned} 封，命中{' '}
                      <span className="text-ds-brand">{formDryRunResult.matched_count}</span> 封
                    </div>
                    {formDryRunResult.samples.length > 0 && (
                      <ul className="space-y-1 text-[11px] text-ds-ink-secondary">
                        {formDryRunResult.samples.map((s) => (
                          <li key={s.id} className="truncate">
                            · {s.subject || '(无主题)'} — {s.from_text}
                          </li>
                        ))}
                      </ul>
                    )}
                  </div>
                )}

                <div className="flex items-center justify-between gap-2 pt-2 border-t border-ds-border">
                  <button
                    type="button"
                    disabled={formDryRunLoading || (!ruleMatchFrom.trim() && !ruleMatchTo.trim() && !ruleMatchSubject.trim())}
                    onClick={() => void handleDryRunRuleForm()}
                    className="inline-flex items-center gap-1.5 px-3 py-1.5 text-xs font-medium text-ds-brand bg-ds-brand-soft hover:bg-ds-subtle border border-ds-brand/30 rounded-[var(--ds-radius-sm)] disabled:opacity-50 cursor-pointer"
                  >
                    {formDryRunLoading ? <Loader2 className="w-3.5 h-3.5 animate-spin" /> : <Play className="w-3 h-3" />}
                    试跑近 30 天
                  </button>
                  <div className="flex items-center gap-2">
                    <button
                      type="button"
                      onClick={() => setRuleFormOpen(false)}
                      className="px-3 py-1.5 text-xs font-medium text-ds-ink bg-ds-surface border border-ds-border-strong rounded-[var(--ds-radius-sm)] hover:bg-ds-subtle cursor-pointer"
                    >
                      取消
                    </button>
                    <button
                      type="submit"
                      className="px-4 py-1.5 text-xs font-medium text-ds-on-fill bg-ds-brand-fill hover:bg-ds-brand-hover rounded-[var(--ds-radius-sm)] cursor-pointer"
                    >
                      保存规则
                    </button>
                  </div>
                </div>
              </form>
            )}

            <div className="bg-ds-surface border border-ds-border rounded-[var(--ds-radius-lg)] divide-y divide-ds-border">
              {rules.length === 0 ? (
                <div className="p-8 text-center text-xs text-ds-ink-secondary">尚未配置分拣规则。</div>
              ) : (
                rules.map((r) => {
                  const preview = ruleDryRuns[r.id]
                  return (
                    <div key={r.id} className="p-4 space-y-2.5">
                      <div className="flex items-center justify-between gap-4 flex-wrap">
                        <div className="min-w-0">
                          <div className="flex items-center gap-2">
                            <Filter className="w-3.5 h-3.5 text-ds-brand" />
                            <span className="text-sm font-semibold text-ds-ink">{r.name}</span>
                            <span className="text-[11px] font-mono tabular-nums text-ds-ink-tertiary">P{r.priority}</span>
                            {!r.enabled && (
                              <span className="px-1.5 py-0.5 text-[10px] bg-ds-subtle text-ds-ink-secondary rounded-[var(--ds-radius-xs)]">
                                已停用
                              </span>
                            )}
                          </div>
                          <div className="mt-1 text-xs text-ds-ink-secondary flex flex-wrap gap-x-3 gap-y-1">
                            {r.match_from && <span>发件人包含：{r.match_from}</span>}
                            {r.match_to && <span>收件人包含：{r.match_to}</span>}
                            {r.match_subject && <span>主题包含：{r.match_subject}</span>}
                            {r.action_copy_folder_path && (
                              <span className="text-ds-brand font-medium">→ 复制到 {r.action_copy_folder_path}</span>
                            )}
                            {r.action_auto_archive && (
                              <span className="text-ds-success font-medium">→ 自动移出线上</span>
                            )}
                          </div>
                        </div>
                        <div className="flex items-center gap-1.5 shrink-0 flex-wrap">
                          <button
                            type="button"
                            disabled={dryRunRuleId === r.id}
                            onClick={() => void handleDryRunSavedRule(r)}
                            className="inline-flex items-center gap-1 px-2.5 py-1.5 text-xs text-ds-brand bg-ds-brand-soft hover:bg-ds-subtle border border-ds-brand/30 rounded-[var(--ds-radius-sm)] cursor-pointer disabled:opacity-50"
                          >
                            {dryRunRuleId === r.id ? <Loader2 className="w-3 h-3 animate-spin" /> : <Play className="w-3 h-3" />}
                            试跑预览
                          </button>
                          <button
                            type="button"
                            disabled={replayingRuleId === r.id}
                            onClick={() => void handleReplaySavedRule(r)}
                            className="inline-flex items-center gap-1 px-2.5 py-1.5 text-xs text-ds-ink bg-ds-surface border border-ds-border-strong hover:bg-ds-subtle rounded-[var(--ds-radius-sm)] cursor-pointer disabled:opacity-50"
                          >
                            {replayingRuleId === r.id ? <Loader2 className="w-3 h-3 animate-spin" /> : <History className="w-3.5 h-3.5" />}
                            回补近 30 天
                          </button>
                          <button
                            type="button"
                            onClick={() => openEditRule(r)}
                            className="px-2.5 py-1.5 text-xs text-ds-ink bg-ds-surface border border-ds-border-strong hover:bg-ds-subtle rounded-[var(--ds-radius-sm)] cursor-pointer"
                          >
                            编辑
                          </button>
                          <button
                            type="button"
                            onClick={() => handleDeleteRule(r)}
                            className="p-1.5 text-ds-ink-secondary hover:text-ds-danger hover:bg-ds-danger-soft rounded-[var(--ds-radius-sm)] cursor-pointer"
                          >
                            <Trash2 className="w-4 h-4" />
                          </button>
                        </div>
                      </div>

                      {preview && (
                        <div className="pt-2 border-t border-ds-border text-xs text-ds-ink-secondary space-y-1">
                          <div className="flex items-center justify-between">
                            <span className="tabular-nums">
                              近 {preview.days} 天扫描 {preview.total_scanned} 封，命中{' '}
                              <strong className="text-ds-brand">{preview.matched_count}</strong> 封
                            </span>
                            <button
                              type="button"
                              onClick={() =>
                                setRuleDryRuns((prev) => {
                                  const next = { ...prev }
                                  delete next[r.id]
                                  return next
                                })
                              }
                              className="text-[11px] text-ds-ink-secondary hover:text-ds-ink cursor-pointer"
                            >
                              收起
                            </button>
                          </div>
                          {preview.samples.map((s) => (
                            <div key={s.id} className="text-[11px] text-ds-ink-tertiary truncate">
                              · {s.subject || '(无主题)'} — {s.from_text}
                            </div>
                          ))}
                        </div>
                      )}
                    </div>
                  )
                })
              )}
            </div>
          </div>
        )}
      </div>

      {/* OAuth Start + Manual Callback Paste Modal */}
      {oauthModalAccount && oauthStart && (
        <div
          className="fixed inset-0 bg-ds-scrim flex items-center justify-center p-4 z-50"
          onClick={() => setOAuthModalAccount(null)}
        >
          <div
            className="bg-ds-elevated border border-ds-border-strong rounded-[var(--ds-radius-xl)] max-w-lg w-full p-5 space-y-4 shadow-xl"
            onClick={(e) => e.stopPropagation()}
          >
            <div>
              <h3 className="text-base font-semibold text-ds-ink">
                OAuth2 授权：{oauthModalAccount.name}
              </h3>
              <p className="text-xs text-ds-ink-secondary mt-1">
                目标邮箱：<span className="font-mono text-ds-ink">{oauthModalAccount.email}</span>
                （系统会核对授权返回的邮箱地址，防止绑定错账号）。
              </p>
            </div>

            <div className="space-y-2">
              <div className="text-xs font-medium text-ds-ink">方式 1：打开授权页完成登录</div>
              <a
                href={oauthStart.auth_url}
                target="_blank"
                rel="noopener noreferrer"
                className="inline-flex items-center gap-1.5 px-3 py-1.5 text-xs font-medium text-ds-on-fill bg-ds-brand-fill hover:bg-ds-brand-hover rounded-[var(--ds-radius-sm)]"
              >
                <ExternalLink className="w-3.5 h-3.5" />
                打开 {oauthStart.provider === 'google' ? 'Google' : 'Microsoft'} 授权页面
              </a>
            </div>

            <form onSubmit={submitManualCallback} className="space-y-2 pt-3 border-t border-ds-border">
              <label className="block text-xs font-medium text-ds-ink-secondary">
                方式 2：手动粘贴回调地址（在其他浏览器授权或无法直达回调端口时使用）
              </label>
              <input
                type="url"
                required
                value={manualCallbackUrl}
                onChange={(e) => setManualCallbackUrl(e.target.value)}
                placeholder="https://.../api/oauth/google/callback?code=...&state=..."
                className="w-full px-3 py-2 text-xs font-mono bg-ds-surface text-ds-ink placeholder:text-ds-ink-tertiary border border-ds-border-strong rounded-[var(--ds-radius-sm)] focus:outline-none focus:border-ds-border-focus"
              />
              <div className="flex justify-end gap-2 pt-2">
                <button
                  type="button"
                  onClick={() => setOAuthModalAccount(null)}
                  className="px-3 py-1.5 text-xs font-medium text-ds-ink bg-ds-surface border border-ds-border-strong rounded-[var(--ds-radius-sm)] hover:bg-ds-subtle cursor-pointer"
                >
                  关闭
                </button>
                <button
                  type="submit"
                  className="px-4 py-1.5 text-xs font-medium text-ds-on-fill bg-ds-brand-fill hover:bg-ds-brand-hover rounded-[var(--ds-radius-sm)] cursor-pointer"
                >
                  完成绑定
                </button>
              </div>
            </form>
          </div>
        </div>
      )}

      {/* Account Identities / Aliases Management Modal */}
      {identityModalAccount && (
        <div
          className="fixed inset-0 bg-ds-scrim flex items-center justify-center p-4 z-50"
          onClick={() => setIdentityModalAccount(null)}
        >
          <div
            className="bg-ds-elevated border border-ds-border-strong rounded-[var(--ds-radius-xl)] max-w-2xl w-full max-h-[88vh] flex flex-col overflow-hidden shadow-xl"
            onClick={(e) => e.stopPropagation()}
          >
            <div className="px-5 py-3.5 border-b border-ds-border flex items-center justify-between gap-3 bg-ds-subtle">
              <div>
                <h3 className="text-sm font-semibold text-ds-ink">
                  发件身份与别名：{identityModalAccount.name}
                </h3>
                <p className="text-[11px] text-ds-ink-secondary mt-0.5">
                  配置常用别名、显示名与签名，回复邮件时自动匹配原收件地址。
                </p>
              </div>
              <button
                type="button"
                onClick={() => setIdentityModalAccount(null)}
                className="p-1 text-ds-ink-secondary hover:text-ds-ink rounded-[var(--ds-radius-xs)] cursor-pointer"
              >
                <X className="w-4 h-4" />
              </button>
            </div>

            <div className="p-5 overflow-y-auto space-y-4">
              <div className="divide-y divide-ds-border">
                {identities.length === 0 ? (
                  <div className="text-xs text-ds-ink-secondary py-4 text-center">
                    暂无预设发件身份（默认使用账号主邮箱 {identityModalAccount.email}）。
                  </div>
                ) : (
                  identities.map((idn) => (
                    <div key={idn.id} className="py-3 flex items-start justify-between gap-3">
                      <div className="min-w-0 space-y-0.5">
                        <div className="flex items-center gap-2 flex-wrap">
                          <span className="text-xs font-mono font-semibold text-ds-ink">{idn.email}</span>
                          {idn.display_name && (
                            <span className="text-xs text-ds-ink-secondary">({idn.display_name})</span>
                          )}
                          {idn.is_default && (
                            <span className="inline-flex items-center gap-0.5 px-1.5 py-0.5 text-[10px] font-medium bg-ds-brand-soft text-ds-brand border border-ds-brand/25 rounded-[var(--ds-radius-xs)]">
                              <Star className="w-2.5 h-2.5 fill-current" />
                              默认
                            </span>
                          )}
                        </div>
                        {idn.reply_to && (
                          <div className="text-[11px] text-ds-ink-secondary">回复地址：{idn.reply_to}</div>
                        )}
                        {idn.signature && (
                          <div className="text-[11px] text-ds-ink-secondary truncate max-w-md">
                            签名：{idn.signature.replace(/\n/g, ' / ')}
                          </div>
                        )}
                      </div>

                      <div className="flex items-center gap-1 shrink-0">
                        {!idn.is_default && (
                          <button
                            type="button"
                            onClick={() => void handleSetDefaultIdentity(idn)}
                            className="px-2 py-1 text-[11px] text-ds-brand hover:bg-ds-brand-soft rounded-[var(--ds-radius-xs)] cursor-pointer"
                          >
                            设为默认
                          </button>
                        )}
                        <button
                          type="button"
                          onClick={() => startEditIdentity(idn)}
                          className="px-2 py-1 text-[11px] text-ds-ink bg-ds-surface border border-ds-border-strong hover:bg-ds-subtle rounded-[var(--ds-radius-xs)] cursor-pointer"
                        >
                          编辑
                        </button>
                        <button
                          type="button"
                          onClick={() => void handleDeleteIdentity(idn)}
                          className="p-1 text-ds-ink-secondary hover:text-ds-danger hover:bg-ds-danger-soft rounded-[var(--ds-radius-xs)] cursor-pointer"
                          title="删除发件身份"
                        >
                          <Trash2 className="w-3.5 h-3.5" />
                        </button>
                      </div>
                    </div>
                  ))
                )}
              </div>

              <form onSubmit={submitIdentity} className="pt-4 border-t border-ds-border space-y-3">
                <div className="flex items-center justify-between">
                  <h4 className="text-xs font-semibold text-ds-ink">
                    {editingIdentityId ? '编辑发件身份' : '添加发件身份 / 别名'}
                  </h4>
                  {editingIdentityId && (
                    <button
                      type="button"
                      onClick={resetIdentityForm}
                      className="text-[11px] text-ds-ink-secondary hover:text-ds-ink cursor-pointer"
                    >
                      取消编辑
                    </button>
                  )}
                </div>

                <div className="grid grid-cols-1 sm:grid-cols-2 gap-2.5">
                  <div>
                    <label className="block text-[11px] font-medium text-ds-ink-secondary mb-1">发件邮箱地址</label>
                    <input
                      required
                      type="email"
                      value={idnEmail}
                      onChange={(e) => setIdnEmail(e.target.value)}
                      placeholder="如 alias@example.org"
                      className="w-full px-2.5 py-1.5 text-xs font-mono bg-ds-surface text-ds-ink placeholder:text-ds-ink-tertiary border border-ds-border-strong rounded-[var(--ds-radius-sm)]"
                    />
                  </div>
                  <div>
                    <label className="block text-[11px] font-medium text-ds-ink-secondary mb-1">显示名（可选）</label>
                    <input
                      type="text"
                      value={idnDisplayName}
                      onChange={(e) => setIdnDisplayName(e.target.value)}
                      placeholder="如 示例用户"
                      className="w-full px-2.5 py-1.5 text-xs bg-ds-surface text-ds-ink placeholder:text-ds-ink-tertiary border border-ds-border-strong rounded-[var(--ds-radius-sm)]"
                    />
                  </div>
                </div>

                <div className="grid grid-cols-1 sm:grid-cols-2 gap-2.5 items-end">
                  <div>
                    <label className="block text-[11px] font-medium text-ds-ink-secondary mb-1">回复地址（可选）</label>
                    <input
                      type="email"
                      value={idnReplyTo}
                      onChange={(e) => setIdnReplyTo(e.target.value)}
                      placeholder="留空则回复到本发件地址"
                      className="w-full px-2.5 py-1.5 text-xs font-mono bg-ds-surface text-ds-ink placeholder:text-ds-ink-tertiary border border-ds-border-strong rounded-[var(--ds-radius-sm)]"
                    />
                  </div>
                  <label className="inline-flex items-center gap-2 text-xs text-ds-ink pb-1.5 cursor-pointer">
                    <input
                      type="checkbox"
                      checked={idnIsDefault}
                      onChange={(e) => setIdnIsDefault(e.target.checked)}
                      className="rounded border-ds-border-strong accent-[var(--ds-brand-fill)]"
                    />
                    设为默认发件人
                  </label>
                </div>

                <div>
                  <label className="block text-[11px] font-medium text-ds-ink-secondary mb-1">邮件签名（可选）</label>
                  <textarea
                    rows={2}
                    value={idnSignature}
                    onChange={(e) => setIdnSignature(e.target.value)}
                    placeholder="发信或回复时自动附加的签名"
                    className="w-full px-2.5 py-1.5 text-xs bg-ds-surface text-ds-ink placeholder:text-ds-ink-tertiary border border-ds-border-strong rounded-[var(--ds-radius-sm)] resize-y"
                  />
                </div>

                <div className="flex justify-end">
                  <button
                    type="submit"
                    className="px-3.5 py-1.5 text-xs font-medium text-ds-on-fill bg-ds-brand-fill hover:bg-ds-brand-hover rounded-[var(--ds-radius-sm)] cursor-pointer"
                  >
                    {editingIdentityId ? '保存修改' : '添加身份'}
                  </button>
                </div>
              </form>
            </div>
          </div>
        </div>
      )}
    </div>
  )
}
