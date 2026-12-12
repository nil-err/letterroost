import { useCallback, useEffect, useState, type FormEvent } from 'react'
import {
  AtSign,
  Ban,
  CheckCircle2,
  ExternalLink,
  Filter,
  KeyRound,
  Plus,
  RefreshCw,
  ShieldAlert,
  Star,
  Trash2,
  X,
} from '../icons'
import { api, ApiError } from '../api'
import type { AccountDTO, AccountIdentityDTO, OAuthStartResponse, TriageRuleDTO } from '../types'
import { formatFullDateTime, syncLampClass } from '../utils'
import { MCPSettingsPanel } from './MCPSettingsPanel'
import { WebhookSettingsPanel } from './WebhookSettingsPanel'

interface SettingsViewProps {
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
  allow_custom_from?: boolean
  allowed_from_domains?: string[]
}

const ACCOUNT_PRESETS: AccountPreset[] = [
  {
    label: 'Gmail (OAuth2)',
    provider_type: 'google',
    imap_host: 'imap.gmail.com',
    imap_port: 993,
    smtp_host: 'smtp.gmail.com',
    smtp_port: 465,
    auth_type: 'oauth2',
    sensitivity: 'personal',
    remote_remove_mode: 'remove_inbox_label',
  },
  {
    label: 'Outlook (OAuth2)',
    provider_type: 'microsoft',
    imap_host: 'outlook.office365.com',
    imap_port: 993,
    smtp_host: 'smtp-mail.outlook.com',
    smtp_port: 587,
    auth_type: 'oauth2',
    sensitivity: 'personal',
    remote_remove_mode: 'expunge',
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
  },
  {
    label: 'QQMail',
    provider_type: 'qqmail',
    imap_host: 'imap.qq.com',
    imap_port: 993,
    smtp_host: 'smtp.qq.com',
    smtp_port: 465,
    auth_type: 'password',
    sensitivity: 'personal',
    remote_remove_mode: 'expunge',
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
  },
]

export function SettingsView({ onNotify, onDataChanged }: SettingsViewProps) {
  const [tab, setTab] = useState<'accounts' | 'rules' | 'webhooks' | 'mcp'>(() => {
    const h = window.location.hash
    if (h.startsWith('#/settings/webhooks')) return 'webhooks'
    if (h.startsWith('#/settings/mcp')) return 'mcp'
    if (h.startsWith('#/settings/rules')) return 'rules'
    return 'accounts'
  })
  const [accounts, setAccounts] = useState<AccountDTO[]>([])
  const [rules, setRules] = useState<TriageRuleDTO[]>([])
  const [loading, setLoading] = useState(true)

  // Account form state
  const [editingAccountId, setEditingAccountId] = useState<string | null>(null)
  const [editingAccountHasMessages, setEditingAccountHasMessages] = useState(false)
  const [accFormOpen, setAccFormOpen] = useState(false)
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

  // Rule form state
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

  const refreshAll = useCallback(async () => {
    setLoading(true)
    try {
      const [accRes, ruleRes] = await Promise.all([api.listAccounts(), api.listRules()])
      setAccounts(accRes.accounts)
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
    setAccAllowCustomFrom(Boolean(p.allow_custom_from))
    setAccAllowedDomainsText((p.allowed_from_domains || []).join(', '))
    setAccAppendSentIMAP(false)
  }

  const openCreateAccount = () => {
    setEditingAccountId(null)
    setEditingAccountHasMessages(false)
    setAccName('')
    setAccEmail('')
    setAccPassword('')
    setAccTrigger('manual')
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
    setAccFormOpen(true)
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
      await refreshAll()
      onDataChanged()
    } catch (err) {
      onNotify(err instanceof ApiError ? err.message : '保存账号失败', true)
    }
  }

  const handleDisableAccount = async (a: AccountDTO) => {
    if (
      !window.confirm(
        `确认停用账号「${a.name}」并清除已存储凭据？将立即停止同步并清空密码/OAuth Token，同时完整保留全部本地归档邮件、FTS5 检索索引与处理夹关系。`,
      )
    ) {
      return
    }
    try {
      await api.disableAccount(a.id)
      onNotify(`已停用账号「${a.name}」并清除凭据（本地归档历史完整保留）`)
      await refreshAll()
      onDataChanged()
    } catch (err) {
      onNotify(err instanceof ApiError ? err.message : '停用账号失败', true)
    }
  }

  const handleDeleteAccount = async (a: AccountDTO) => {
    if (!window.confirm(`确认删除空账号「${a.name}」？（仅允许删除尚无本地归档邮件的账号）`)) {
      return
    }
    try {
      await api.deleteAccount(a.id)
      onNotify(`已删除空账号「${a.name}」`)
      await refreshAll()
      onDataChanged()
    } catch (err) {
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
      onNotify(`账号「${oauthModalAccount.name}」已完成 OAuth2 离线回调绑定`)
      setOAuthModalAccount(null)
      setOAuthStart(null)
      setManualCallbackUrl('')
      await refreshAll()
      onDataChanged()
    } catch (err) {
      onNotify(err instanceof ApiError ? err.message : '回调 URL 绑定失败', true)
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
      onNotify(err instanceof ApiError ? err.message : '加载发信身份失败', true)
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
        onNotify(`已更新发信身份「${idnEmail.trim()}」`)
      } else {
        await api.createIdentity(identityModalAccount.id, payload)
        onNotify(`已添加发信身份「${idnEmail.trim()}」`)
      }
      resetIdentityForm()
      const res = await api.listIdentities(identityModalAccount.id)
      setIdentities(res.identities)
      await refreshAll()
      onDataChanged()
    } catch (err) {
      onNotify(err instanceof ApiError ? err.message : '保存发信身份失败', true)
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
      onNotify(`已将「${idn.email}」设为默认发信身份`)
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
    if (!window.confirm(`确认删除发信身份「${idn.email}」？`)) return
    try {
      await api.deleteIdentity(identityModalAccount.id, idn.id)
      onNotify(`已删除发信身份「${idn.email}」`)
      const res = await api.listIdentities(identityModalAccount.id)
      setIdentities(res.identities)
      await refreshAll()
      onDataChanged()
    } catch (err) {
      onNotify(err instanceof ApiError ? err.message : '删除发信身份失败', true)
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
    setRuleFormOpen(true)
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
        onNotify(`已更新分拣规则「${ruleName.trim()}」`)
      } else {
        await api.createRule(payload)
        onNotify(`已创建分拣规则「${ruleName.trim()}」`)
      }
      setRuleFormOpen(false)
      await refreshAll()
    } catch (err) {
      onNotify(err instanceof ApiError ? err.message : '保存分拣规则失败', true)
    }
  }

  const handleDeleteRule = async (r: TriageRuleDTO) => {
    if (!window.confirm(`确认删除分拣规则「${r.name}」？`)) return
    try {
      await api.deleteRule(r.id)
      onNotify(`已删除规则「${r.name}」`)
      await refreshAll()
    } catch (err) {
      onNotify(err instanceof ApiError ? err.message : '删除规则失败', true)
    }
  }

  return (
    <div className="h-full overflow-y-auto bg-[#F7F8FA]">
      <div className="max-w-5xl mx-auto px-6 py-6">
        <div className="flex items-center justify-between gap-4 mb-6">
          <div>
            <h1 className="text-lg font-semibold text-[#101828]">系统设置与账号管理</h1>
            <a href="./api/auth/security" className="text-xs font-medium text-[#1D4ED8] underline">
              安全设置 · 绑定或更换 TOTP 验证器
            </a>
            <p className="text-xs text-[#667085] mt-0.5">
              凭据全部经 AES-256-GCM 加密存库，接口严格脱敏，绝不回传明文密码或 Refresh Token。
            </p>
          </div>
          <div className="inline-flex flex-wrap bg-white border border-[#E4E7EC] rounded-lg p-1 gap-0.5">
            <button
              type="button"
              onClick={() => setTab('accounts')}
              className={`px-3 py-1.5 text-xs font-medium rounded-md cursor-pointer ${
                tab === 'accounts' ? 'bg-[#1D4ED8] text-white' : 'text-[#475467] hover:text-[#101828]'
              }`}
            >
              邮箱账号 ({accounts.length})
            </button>
            <button
              type="button"
              onClick={() => setTab('rules')}
              className={`px-3 py-1.5 text-xs font-medium rounded-md cursor-pointer ${
                tab === 'rules' ? 'bg-[#1D4ED8] text-white' : 'text-[#475467] hover:text-[#101828]'
              }`}
            >
              自动分拣规则 ({rules.length})
            </button>
            <button
              type="button"
              onClick={() => setTab('webhooks')}
              className={`px-3 py-1.5 text-xs font-medium rounded-md cursor-pointer ${
                tab === 'webhooks' ? 'bg-[#1D4ED8] text-white' : 'text-[#475467] hover:text-[#101828]'
              }`}
            >
              Webhook 管理
            </button>
            <button
              type="button"
              onClick={() => setTab('mcp')}
              className={`px-3 py-1.5 text-xs font-medium rounded-md cursor-pointer ${
                tab === 'mcp' ? 'bg-[#1D4ED8] text-white' : 'text-[#475467] hover:text-[#101828]'
              }`}
            >
              MCP & Agent 门禁
            </button>
          </div>
        </div>

        {loading ? (
          <div className="text-sm text-[#667085] py-12 text-center">加载中...</div>
        ) : tab === 'accounts' ? (
          <div className="space-y-4">
            <div className="flex justify-end">
              <button
                type="button"
                onClick={openCreateAccount}
                className="inline-flex items-center gap-1.5 px-3 py-2 text-xs font-medium text-white bg-[#1D4ED8] hover:bg-blue-800 rounded-lg cursor-pointer"
              >
                <Plus className="w-4 h-4" />
                添加邮箱账号
              </button>
            </div>

            {accFormOpen && (
              <form
                onSubmit={submitAccount}
                className="bg-white border border-[#D0D5DD] rounded-xl p-5 space-y-4"
              >
                <div className="flex items-center justify-between">
                  <h2 className="text-sm font-semibold text-[#101828]">
                    {editingAccountId ? '编辑邮箱账号' : '新增邮箱账号'}
                  </h2>
                  {!editingAccountId && (
                    <div className="flex flex-wrap gap-1.5">
                      {ACCOUNT_PRESETS.map((p) => (
                        <button
                          key={p.label}
                          type="button"
                          onClick={() => applyPreset(p)}
                          className="px-2 py-1 text-[11px] bg-[#F7F8FA] hover:bg-blue-50 hover:text-[#1D4ED8] border border-[#E4E7EC] rounded cursor-pointer"
                        >
                          {p.label}
                        </button>
                      ))}
                    </div>
                  )}
                </div>

                <div className="grid grid-cols-1 sm:grid-cols-3 gap-3">
                  <div>
                    <label className="block text-xs font-medium text-[#344054] mb-1">账号名（本地归档目录）</label>
                    <input
                      required
                      value={accName}
                      onChange={(e) => setAccName(e.target.value)}
                      placeholder="如 个人邮箱 / 工作邮箱"
                      className="w-full px-2.5 py-1.5 text-sm border border-[#D0D5DD] rounded-lg"
                    />
                  </div>
                  <div>
                    <label className="block text-xs font-medium text-[#344054] mb-1">
                      邮箱地址 {editingAccountHasMessages ? '（已有本地邮件不可改）' : ''}
                    </label>
                    <input
                      required
                      type="email"
                      disabled={editingAccountHasMessages}
                      value={accEmail}
                      onChange={(e) => setAccEmail(e.target.value)}
                      placeholder="owner@example.com"
                      className="w-full px-2.5 py-1.5 text-sm border border-[#D0D5DD] rounded-lg disabled:bg-slate-100 disabled:text-[#667085]"
                    />
                  </div>
                  <div>
                    <label className="block text-xs font-medium text-[#344054] mb-1">认证方式</label>
                    <select
                      value={accAuthType}
                      onChange={(e) => setAccAuthType(e.target.value as 'password' | 'oauth2')}
                      className="w-full px-2.5 py-1.5 text-sm border border-[#D0D5DD] rounded-lg bg-white"
                    >
                      <option value="oauth2">OAuth2 (Gmail / Outlook)</option>
                      <option value="password">口令 / 应用授权码</option>
                    </select>
                  </div>
                </div>

                <div className="grid grid-cols-2 sm:grid-cols-4 gap-3">
                  <div className="col-span-2 sm:col-span-1">
                    <label className="block text-xs font-medium text-[#344054] mb-1">
                      IMAP Host {editingAccountHasMessages ? '（锁定）' : ''}
                    </label>
                    <input
                      required
                      disabled={editingAccountHasMessages}
                      value={accImapHost}
                      onChange={(e) => setAccImapHost(e.target.value)}
                      className="w-full px-2.5 py-1.5 text-sm border border-[#D0D5DD] rounded-lg font-mono disabled:bg-slate-100 disabled:text-[#667085]"
                    />
                  </div>
                  <div>
                    <label className="block text-xs font-medium text-[#344054] mb-1">IMAP 端口</label>
                    <input
                      type="number"
                      value={accImapPort}
                      onChange={(e) => setAccImapPort(Number(e.target.value))}
                      className="w-full px-2.5 py-1.5 text-sm border border-[#D0D5DD] rounded-lg tabular-nums"
                    />
                  </div>
                  <div className="col-span-2 sm:col-span-1">
                    <label className="block text-xs font-medium text-[#344054] mb-1">SMTP Host</label>
                    <input
                      value={accSmtpHost}
                      onChange={(e) => setAccSmtpHost(e.target.value)}
                      className="w-full px-2.5 py-1.5 text-sm border border-[#D0D5DD] rounded-lg font-mono"
                    />
                  </div>
                  <div>
                    <label className="block text-xs font-medium text-[#344054] mb-1">SMTP 端口</label>
                    <input
                      type="number"
                      value={accSmtpPort}
                      onChange={(e) => setAccSmtpPort(Number(e.target.value))}
                      className="w-full px-2.5 py-1.5 text-sm border border-[#D0D5DD] rounded-lg tabular-nums"
                    />
                  </div>
                </div>

                <div className="grid grid-cols-1 sm:grid-cols-3 gap-3">
                  <div>
                    <label className="block text-xs font-medium text-[#344054] mb-1">敏感级别</label>
                    <select
                      value={accSensitivity}
                      onChange={(e) => setAccSensitivity(e.target.value as 'personal' | 'work')}
                      className="w-full px-2.5 py-1.5 text-sm border border-[#D0D5DD] rounded-lg bg-white"
                    >
                      <option value="personal">personal（个人）</option>
                      <option value="work">work（工作邮箱 · 强隔离）</option>
                    </select>
                  </div>
                  <div>
                    <label className="block text-xs font-medium text-[#344054] mb-1">远端移出触发</label>
                    <select
                      value={accTrigger}
                      onChange={(e) => setAccTrigger(e.target.value as 'manual' | 'auto')}
                      className="w-full px-2.5 py-1.5 text-sm border border-[#D0D5DD] rounded-lg bg-white"
                    >
                      <option value="manual">manual（本地落盘保留线上，手动/Agent 确认后移出）</option>
                      <option value="auto">auto（本地落盘后自动移出线上，保留本地归档）</option>
                    </select>
                  </div>
                  <div>
                    <label className="block text-xs font-medium text-[#344054] mb-1">远端移出方式</label>
                    <select
                      value={accRemoveMode}
                      onChange={(e) =>
                        setAccRemoveMode(e.target.value as 'remove_inbox_label' | 'expunge' | 'move_trash')
                      }
                      className="w-full px-2.5 py-1.5 text-sm border border-[#D0D5DD] rounded-lg bg-white"
                    >
                      <option value="remove_inbox_label">remove_inbox_label（Gmail 仅移出 INBOX，留 All Mail）</option>
                      <option value="expunge">expunge（精准 UID EXPUNGE）</option>
                      <option value="move_trash">move_trash（移动至 Trash）</option>
                    </select>
                  </div>
                </div>

                {accAuthType === 'password' && (
                  <div>
                    <label className="block text-xs font-medium text-[#344054] mb-1">
                      IMAP/SMTP 口令 / 应用专用授权码 {editingAccountId ? '（留空则保持原加密凭据不变）' : ''}
                    </label>
                    <input
                      type="password"
                      value={accPassword}
                      onChange={(e) => setAccPassword(e.target.value)}
                      placeholder="输入口令或授权码"
                      className="w-full max-w-md px-2.5 py-1.5 text-sm border border-[#D0D5DD] rounded-lg"
                    />
                  </div>
                )}

                <div className="p-3 bg-[#F7F8FA] border border-[#E4E7EC] rounded-lg space-y-2.5">
                  <div className="flex flex-wrap items-center gap-5">
                    <label className="inline-flex items-center gap-2 text-xs font-medium text-[#344054] cursor-pointer">
                      <input
                        type="checkbox"
                        checked={accAllowCustomFrom}
                        onChange={(e) => setAccAllowCustomFrom(e.target.checked)}
                        className="rounded border-[#D0D5DD] text-[#1D4ED8]"
                      />
                      允许自定义发信别名 (allow_custom_from · 适用于 Purelymail 等动态别名域名)
                    </label>
                    <label className="inline-flex items-center gap-2 text-xs text-[#344054] cursor-pointer">
                      <input
                        type="checkbox"
                        checked={accAppendSentIMAP}
                        onChange={(e) => setAccAppendSentIMAP(e.target.checked)}
                        className="rounded border-[#D0D5DD] text-[#1D4ED8]"
                      />
                      发信后异步 IMAP APPEND 到远端 Sent（默认关闭）
                    </label>
                  </div>
                  {accAllowCustomFrom && (
                    <div>
                      <label className="block text-xs font-medium text-[#344054] mb-1">
                        允许自定义发信域名白名单（逗号分隔，留空将拒绝自定义地址）
                      </label>
                      <input
                        type="text"
                        value={accAllowedDomainsText}
                        onChange={(e) => setAccAllowedDomainsText(e.target.value)}
                        placeholder="如 example.org"
                        className="w-full max-w-md px-2.5 py-1.5 text-xs font-mono bg-white border border-[#D0D5DD] rounded-lg"
                      />
                    </div>
                  )}
                </div>

                <div className="flex justify-end gap-2 pt-2">
                  <button
                    type="button"
                    onClick={() => setAccFormOpen(false)}
                    className="px-3 py-1.5 text-xs font-medium text-[#344054] border border-[#D0D5DD] rounded-lg hover:bg-slate-50 cursor-pointer"
                  >
                    取消
                  </button>
                  <button
                    type="submit"
                    className="px-4 py-1.5 text-xs font-medium text-white bg-[#1D4ED8] hover:bg-blue-800 rounded-lg cursor-pointer"
                  >
                    保存账号
                  </button>
                </div>
              </form>
            )}

            {/* Account Cards */}
            <div className="space-y-3">
              {accounts.map((a) => {
                const lamp = syncLampClass(a.sync_status)
                return (
                  <div
                    key={a.id}
                    className="bg-white border border-[#E4E7EC] rounded-xl p-4 flex flex-col sm:flex-row sm:items-center justify-between gap-4"
                  >
                    <div className="min-w-0 space-y-1">
                      <div className="flex items-center gap-2 flex-wrap">
                        <span className={`w-2.5 h-2.5 rounded-full ${lamp.dot}`} />
                        <span className="text-sm font-semibold text-[#101828]">{a.name}</span>
                        <span className="text-xs text-[#475467]">{a.email || '(未填邮箱)'}</span>
                        {a.sensitivity === 'work' && (
                          <span className="px-1.5 py-0.5 text-[10px] font-medium bg-sky-50 text-sky-800 border border-sky-200 rounded">
                            work
                          </span>
                        )}
                        <span className="px-1.5 py-0.5 text-[10px] font-mono bg-slate-100 text-[#475467] rounded">
                          {a.remote_remove_mode}
                        </span>
                        {a.allow_custom_from && (
                          <span className="px-1.5 py-0.5 text-[10px] font-mono bg-emerald-50 text-emerald-700 border border-emerald-200 rounded">
                            动态别名: {(a.allowed_from_domains || []).join(', ') || '未配域名'}
                          </span>
                        )}
                      </div>

                      <div className="text-xs text-[#667085] flex items-center flex-wrap gap-x-3 gap-y-1">
                        <span className="font-mono">
                          IMAP {a.imap_host || '未配'}:{a.imap_port} · SMTP {a.smtp_host || '未配'}:{a.smtp_port}
                        </span>
                        <span>
                          {a.auth_type === 'oauth2' ? (
                            a.oauth_connected ? (
                              <span className="inline-flex items-center gap-1 text-emerald-700 font-medium">
                                <CheckCircle2 className="w-3.5 h-3.5" />
                                OAuth2 已绑定
                              </span>
                            ) : (
                              <span className="text-amber-700">OAuth2 未授权</span>
                            )
                          ) : a.has_credentials ? (
                            <span className="text-emerald-700">已加密保存口令</span>
                          ) : (
                            <span className="text-amber-700">未配置口令</span>
                          )}
                        </span>
                        {a.last_sync_at && (
                          <span className="tabular-nums">上次同步：{formatFullDateTime(a.last_sync_at)}</span>
                        )}
                      </div>

                      {a.last_error && (
                        <div className="inline-flex items-center gap-1.5 text-xs text-[#B91C1C] bg-red-50 border border-red-200 rounded px-2 py-1 mt-1">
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
                          className="inline-flex items-center gap-1 px-2.5 py-1.5 text-xs font-medium text-[#1D4ED8] bg-blue-50 hover:bg-blue-100 border border-blue-200 rounded-lg cursor-pointer"
                        >
                          <KeyRound className="w-3.5 h-3.5" />
                          OAuth 授权 / 粘贴回调
                        </button>
                      )}
                      <button
                        type="button"
                        onClick={async () => {
                          await api.syncAccount(a.id)
                          onNotify(`已触发「${a.name}」立即同步`)
                        }}
                        className="inline-flex items-center gap-1 px-2.5 py-1.5 text-xs font-medium text-[#344054] bg-white border border-[#D0D5DD] hover:bg-slate-50 rounded-lg cursor-pointer"
                      >
                        <RefreshCw className="w-3.5 h-3.5" />
                        同步
                      </button>
                      <button
                        type="button"
                        onClick={() => void openIdentityManager(a)}
                        className="inline-flex items-center gap-1 px-2.5 py-1.5 text-xs font-medium text-[#344054] bg-white border border-[#D0D5DD] hover:bg-slate-50 rounded-lg cursor-pointer"
                      >
                        <AtSign className="w-3.5 h-3.5 text-[#1D4ED8]" />
                        身份/别名 ({a.identities?.length ?? 0})
                      </button>
                      <button
                        type="button"
                        onClick={() => openEditAccount(a)}
                        className="px-2.5 py-1.5 text-xs font-medium text-[#344054] bg-white border border-[#D0D5DD] hover:bg-slate-50 rounded-lg cursor-pointer"
                      >
                        编辑
                      </button>
                      {(a.has_credentials || a.sync_status !== 'disabled') && (
                        <button
                          type="button"
                          onClick={() => handleDisableAccount(a)}
                          className="inline-flex items-center gap-1 px-2.5 py-1.5 text-xs font-medium text-amber-800 bg-amber-50 hover:bg-amber-100 border border-amber-200 rounded-lg cursor-pointer"
                          title="停止同步并清除凭据，完整保留本地归档记录与处理夹"
                        >
                          <Ban className="w-3.5 h-3.5" />
                          停用并清除凭据
                        </button>
                      )}
                      {a.message_count === 0 ? (
                        <button
                          type="button"
                          onClick={() => handleDeleteAccount(a)}
                          className="p-1.5 text-[#667085] hover:text-[#B91C1C] hover:bg-red-50 rounded-lg cursor-pointer"
                          title="删除空账号配置"
                        >
                          <Trash2 className="w-4 h-4" />
                        </button>
                      ) : (
                        <span
                          title="已有历史本地归档邮件，禁止物理删除以防级联清库；如需停止请点击「停用并清除凭据」"
                          className="px-2 py-1 text-[11px] text-[#667085] bg-slate-100 rounded tabular-nums"
                        >
                          {a.message_count} 封本地归档受保护
                        </span>
                      )}
                    </div>
                  </div>
                )
              })}
            </div>
          </div>
        ) : tab === 'webhooks' ? (
          <WebhookSettingsPanel accounts={accounts} onNotify={onNotify} />
        ) : tab === 'mcp' ? (
          <MCPSettingsPanel accounts={accounts} onNotify={onNotify} />
        ) : (
          /* Triage Rules Tab */
          <div className="space-y-4">
            <div className="flex justify-end">
              <button
                type="button"
                onClick={openCreateRule}
                className="inline-flex items-center gap-1.5 px-3 py-2 text-xs font-medium text-white bg-[#1D4ED8] hover:bg-blue-800 rounded-lg cursor-pointer"
              >
                <Plus className="w-4 h-4" />
                新建分拣规则
              </button>
            </div>

            {ruleFormOpen && (
              <form
                onSubmit={submitRule}
                className="bg-white border border-[#D0D5DD] rounded-xl p-5 space-y-4"
              >
                <h2 className="text-sm font-semibold text-[#101828]">
                  {editingRuleId ? '编辑分拣规则' : '新建自动分拣规则'}
                </h2>

                <div className="grid grid-cols-1 sm:grid-cols-3 gap-3">
                  <div>
                    <label className="block text-xs font-medium text-[#344054] mb-1">规则名称</label>
                    <input
                      required
                      value={ruleName}
                      onChange={(e) => setRuleName(e.target.value)}
                      placeholder="如：发票自动归入财务夹"
                      className="w-full px-2.5 py-1.5 text-sm border border-[#D0D5DD] rounded-lg"
                    />
                  </div>
                  <div>
                    <label className="block text-xs font-medium text-[#344054] mb-1">适用账号（可选）</label>
                    <select
                      value={ruleAccountId}
                      onChange={(e) => setRuleAccountId(e.target.value)}
                      className="w-full px-2.5 py-1.5 text-sm border border-[#D0D5DD] rounded-lg bg-white"
                    >
                      <option value="">全部账号</option>
                      {accounts.map((a) => (
                        <option key={a.id} value={a.id}>
                          {a.name}
                        </option>
                      ))}
                    </select>
                  </div>
                  <div>
                    <label className="block text-xs font-medium text-[#344054] mb-1">优先级（越小越先执行）</label>
                    <input
                      type="number"
                      value={rulePriority}
                      onChange={(e) => setRulePriority(Number(e.target.value))}
                      className="w-full px-2.5 py-1.5 text-sm border border-[#D0D5DD] rounded-lg tabular-nums"
                    />
                  </div>
                </div>

                <div className="grid grid-cols-1 sm:grid-cols-3 gap-3">
                  <div>
                    <label className="block text-xs font-medium text-[#344054] mb-1">匹配发件人包含</label>
                    <input
                      value={ruleMatchFrom}
                      onChange={(e) => setRuleMatchFrom(e.target.value)}
                      placeholder="如 receipts@shop.test"
                      className="w-full px-2.5 py-1.5 text-sm border border-[#D0D5DD] rounded-lg"
                    />
                  </div>
                  <div>
                    <label className="block text-xs font-medium text-[#344054] mb-1">匹配收件人/别名包含</label>
                    <input
                      value={ruleMatchTo}
                      onChange={(e) => setRuleMatchTo(e.target.value)}
                      placeholder="如 user@example.org"
                      className="w-full px-2.5 py-1.5 text-sm border border-[#D0D5DD] rounded-lg"
                    />
                  </div>
                  <div>
                    <label className="block text-xs font-medium text-[#344054] mb-1">匹配主题包含</label>
                    <input
                      value={ruleMatchSubject}
                      onChange={(e) => setRuleMatchSubject(e.target.value)}
                      placeholder="如 电子发票"
                      className="w-full px-2.5 py-1.5 text-sm border border-[#D0D5DD] rounded-lg"
                    />
                  </div>
                </div>

                <div className="grid grid-cols-1 sm:grid-cols-2 gap-3 items-end">
                  <div>
                    <label className="block text-xs font-medium text-[#344054] mb-1">动作：复制到处理夹路径</label>
                    <input
                      value={ruleCopyFolder}
                      onChange={(e) => setRuleCopyFolder(e.target.value)}
                      placeholder="如 Collect 或 QQMail 分类/财务"
                      className="w-full px-2.5 py-1.5 text-sm border border-[#D0D5DD] rounded-lg"
                    />
                  </div>
                  <div className="flex items-center gap-5 pb-1.5">
                    <label className="inline-flex items-center gap-2 text-xs text-[#344054] cursor-pointer">
                      <input
                        type="checkbox"
                        checked={ruleAutoArchive}
                        onChange={(e) => setRuleAutoArchive(e.target.checked)}
                        className="rounded border-[#D0D5DD] text-[#1D4ED8]"
                      />
                      命中后自动移出线上（保留本地归档）
                    </label>
                    <label className="inline-flex items-center gap-2 text-xs text-[#344054] cursor-pointer">
                      <input
                        type="checkbox"
                        checked={ruleEnabled}
                        onChange={(e) => setRuleEnabled(e.target.checked)}
                        className="rounded border-[#D0D5DD] text-[#1D4ED8]"
                      />
                      启用规则
                    </label>
                  </div>
                </div>

                <div className="flex justify-end gap-2">
                  <button
                    type="button"
                    onClick={() => setRuleFormOpen(false)}
                    className="px-3 py-1.5 text-xs font-medium text-[#344054] border border-[#D0D5DD] rounded-lg hover:bg-slate-50 cursor-pointer"
                  >
                    取消
                  </button>
                  <button
                    type="submit"
                    className="px-4 py-1.5 text-xs font-medium text-white bg-[#1D4ED8] hover:bg-blue-800 rounded-lg cursor-pointer"
                  >
                    保存规则
                  </button>
                </div>
              </form>
            )}

            <div className="space-y-2.5">
              {rules.length === 0 ? (
                <div className="bg-white border border-[#E4E7EC] rounded-xl p-8 text-center text-xs text-[#667085]">
                  尚未配置自动分拣规则。
                </div>
              ) : (
                rules.map((r) => (
                  <div
                    key={r.id}
                    className="bg-white border border-[#E4E7EC] rounded-xl p-4 flex items-center justify-between gap-4"
                  >
                    <div className="min-w-0">
                      <div className="flex items-center gap-2">
                        <Filter className="w-3.5 h-3.5 text-[#1D4ED8]" />
                        <span className="text-sm font-semibold text-[#101828]">{r.name}</span>
                        <span className="text-[11px] font-mono text-[#667085]">P{r.priority}</span>
                        {!r.enabled && (
                          <span className="px-1.5 py-0.5 text-[10px] bg-slate-100 text-[#667085] rounded">
                            已停用
                          </span>
                        )}
                      </div>
                      <div className="mt-1 text-xs text-[#475467] flex flex-wrap gap-x-3 gap-y-1">
                        {r.match_from && <span>From 包含: {r.match_from}</span>}
                        {r.match_to && <span>To 包含: {r.match_to}</span>}
                        {r.match_subject && <span>主题包含: {r.match_subject}</span>}
                        {r.action_copy_folder_path && (
                          <span className="text-indigo-700 font-medium">
                            → 复制到 {r.action_copy_folder_path}
                          </span>
                        )}
                        {r.action_auto_archive && (
                          <span className="text-emerald-700 font-medium">→ 自动移出线上（保留本地归档）</span>
                        )}
                      </div>
                    </div>
                    <div className="flex items-center gap-1.5 shrink-0">
                      <button
                        type="button"
                        onClick={() => openEditRule(r)}
                        className="px-2.5 py-1.5 text-xs font-medium text-[#344054] border border-[#D0D5DD] hover:bg-slate-50 rounded-lg cursor-pointer"
                      >
                        编辑
                      </button>
                      <button
                        type="button"
                        onClick={() => handleDeleteRule(r)}
                        className="p-1.5 text-[#667085] hover:text-[#B91C1C] hover:bg-red-50 rounded-lg cursor-pointer"
                      >
                        <Trash2 className="w-4 h-4" />
                      </button>
                    </div>
                  </div>
                ))
              )}
            </div>
          </div>
        )}
      </div>

      {/* OAuth Start + Manual Callback Paste Modal */}
      {oauthModalAccount && oauthStart && (
        <div
          className="fixed inset-0 bg-slate-900/50 flex items-center justify-center p-4 z-50"
          onClick={() => setOAuthModalAccount(null)}
        >
          <div
            className="bg-white border border-[#E4E7EC] rounded-xl max-w-lg w-full p-5 space-y-4 shadow-xl"
            onClick={(e) => e.stopPropagation()}
          >
            <div>
              <h3 className="text-base font-semibold text-[#101828]">
                OAuth2 授权绑定：{oauthModalAccount.name}
              </h3>
              <p className="text-xs text-[#667085] mt-1">
                目标邮箱：<span className="font-mono text-[#101828]">{oauthModalAccount.email}</span>
                （系统将强校验授权返回的真实邮箱，防止绑定错账号）。
              </p>
            </div>

            <div className="p-3 bg-[#F7F8FA] border border-[#E4E7EC] rounded-lg space-y-2">
              <div className="text-xs font-medium text-[#344054]">方式 1：浏览器直接打开授权页完成回调</div>
              <a
                href={oauthStart.auth_url}
                target="_blank"
                rel="noopener noreferrer"
                className="inline-flex items-center gap-1.5 px-3 py-1.5 text-xs font-medium text-white bg-[#1D4ED8] hover:bg-blue-800 rounded-lg"
              >
                <ExternalLink className="w-3.5 h-3.5" />
                打开 {oauthStart.provider === 'google' ? 'Google' : 'Microsoft'} 授权页面
              </a>
            </div>

            <form onSubmit={submitManualCallback} className="space-y-2 pt-2 border-t border-[#E4E7EC]">
              <label className="block text-xs font-medium text-[#344054]">
                方式 2：离线粘贴完整回调 URL（若在其他浏览器或无法直达回调端口时使用）
              </label>
              <input
                type="url"
                required
                value={manualCallbackUrl}
                onChange={(e) => setManualCallbackUrl(e.target.value)}
                placeholder="https://.../api/oauth/google/callback?code=...&state=..."
                className="w-full px-3 py-2 text-xs font-mono border border-[#D0D5DD] rounded-lg focus:outline-none focus:border-[#1D4ED8]"
              />
              <div className="flex justify-end gap-2 pt-2">
                <button
                  type="button"
                  onClick={() => setOAuthModalAccount(null)}
                  className="px-3 py-1.5 text-xs font-medium text-[#344054] border border-[#D0D5DD] rounded-lg hover:bg-slate-50 cursor-pointer"
                >
                  关闭
                </button>
                <button
                  type="submit"
                  className="px-4 py-1.5 text-xs font-medium text-white bg-[#1D4ED8] hover:bg-blue-800 rounded-lg cursor-pointer"
                >
                  提交回调 URL 完成绑定
                </button>
              </div>
            </form>
          </div>
        </div>
      )}

      {/* Account Identities / Aliases Management Modal */}
      {identityModalAccount && (
        <div
          className="fixed inset-0 bg-slate-900/50 flex items-center justify-center p-4 z-50"
          onClick={() => setIdentityModalAccount(null)}
        >
          <div
            className="bg-white border border-[#E4E7EC] rounded-xl max-w-2xl w-full max-h-[88vh] flex flex-col overflow-hidden shadow-xl"
            onClick={(e) => e.stopPropagation()}
          >
            <div className="px-5 py-3.5 border-b border-[#E4E7EC] flex items-center justify-between gap-3 bg-[#F7F8FA]">
              <div>
                <h3 className="text-sm font-semibold text-[#101828]">
                  发信身份与常用别名：{identityModalAccount.name}
                </h3>
                <p className="text-[11px] text-[#667085] mt-0.5">
                  预设发信别名、显示名、Reply-To 与签名；Smart Reply-From 回复时将自动匹配。
                </p>
              </div>
              <button
                type="button"
                onClick={() => setIdentityModalAccount(null)}
                className="p-1 text-[#667085] hover:text-[#101828] rounded cursor-pointer"
              >
                <X className="w-4 h-4" />
              </button>
            </div>

            <div className="p-5 overflow-y-auto space-y-4">
              {/* Existing Identities List */}
              <div className="space-y-2">
                {identities.length === 0 ? (
                  <div className="text-xs text-[#667085] bg-[#F7F8FA] border border-[#E4E7EC] rounded-lg p-4 text-center">
                    暂无预设发信身份（默认使用账号主邮箱 {identityModalAccount.email}）。
                  </div>
                ) : (
                  identities.map((idn) => (
                    <div
                      key={idn.id}
                      className="border border-[#E4E7EC] rounded-lg p-3 flex items-start justify-between gap-3"
                    >
                      <div className="min-w-0 space-y-0.5">
                        <div className="flex items-center gap-2 flex-wrap">
                          <span className="text-xs font-mono font-semibold text-[#101828]">{idn.email}</span>
                          {idn.display_name && (
                            <span className="text-xs text-[#475467]">({idn.display_name})</span>
                          )}
                          {idn.is_default && (
                            <span className="inline-flex items-center gap-0.5 px-1.5 py-0.5 text-[10px] font-medium bg-blue-50 text-[#1D4ED8] border border-blue-200 rounded">
                              <Star className="w-2.5 h-2.5 fill-current" />
                              默认
                            </span>
                          )}
                        </div>
                        {idn.reply_to && (
                          <div className="text-[11px] text-[#667085]">Reply-To: {idn.reply_to}</div>
                        )}
                        {idn.signature && (
                          <div className="text-[11px] text-[#667085] truncate max-w-md">
                            签名：{idn.signature.replace(/\n/g, ' / ')}
                          </div>
                        )}
                      </div>

                      <div className="flex items-center gap-1 shrink-0">
                        {!idn.is_default && (
                          <button
                            type="button"
                            onClick={() => void handleSetDefaultIdentity(idn)}
                            className="px-2 py-1 text-[11px] text-[#1D4ED8] hover:bg-blue-50 rounded cursor-pointer"
                          >
                            设为默认
                          </button>
                        )}
                        <button
                          type="button"
                          onClick={() => startEditIdentity(idn)}
                          className="px-2 py-1 text-[11px] text-[#344054] border border-[#D0D5DD] hover:bg-slate-50 rounded cursor-pointer"
                        >
                          编辑
                        </button>
                        <button
                          type="button"
                          onClick={() => void handleDeleteIdentity(idn)}
                          className="p-1 text-[#667085] hover:text-[#B91C1C] hover:bg-red-50 rounded cursor-pointer"
                          title="删除发信身份"
                        >
                          <Trash2 className="w-3.5 h-3.5" />
                        </button>
                      </div>
                    </div>
                  ))
                )}
              </div>

              {/* Create / Edit Identity Form */}
              <form
                onSubmit={submitIdentity}
                className="bg-[#F7F8FA] border border-[#E4E7EC] rounded-lg p-4 space-y-3"
              >
                <div className="flex items-center justify-between">
                  <h4 className="text-xs font-semibold text-[#101828]">
                    {editingIdentityId ? '编辑发信身份' : '添加常用别名 / 发信身份'}
                  </h4>
                  {editingIdentityId && (
                    <button
                      type="button"
                      onClick={resetIdentityForm}
                      className="text-[11px] text-[#667085] hover:text-[#101828] cursor-pointer"
                    >
                      取消编辑
                    </button>
                  )}
                </div>

                <div className="grid grid-cols-1 sm:grid-cols-2 gap-2.5">
                  <div>
                    <label className="block text-[11px] font-medium text-[#344054] mb-1">发信邮箱地址</label>
                    <input
                      required
                      type="email"
                      value={idnEmail}
                      onChange={(e) => setIdnEmail(e.target.value)}
                      placeholder="如 user@example.org"
                      className="w-full px-2.5 py-1.5 text-xs font-mono bg-white border border-[#D0D5DD] rounded-md"
                    />
                  </div>
                  <div>
                    <label className="block text-[11px] font-medium text-[#344054] mb-1">显示名（可选）</label>
                    <input
                      type="text"
                      value={idnDisplayName}
                      onChange={(e) => setIdnDisplayName(e.target.value)}
                      placeholder="如 示例用户"
                      className="w-full px-2.5 py-1.5 text-xs bg-white border border-[#D0D5DD] rounded-md"
                    />
                  </div>
                </div>

                <div className="grid grid-cols-1 sm:grid-cols-2 gap-2.5 items-end">
                  <div>
                    <label className="block text-[11px] font-medium text-[#344054] mb-1">Reply-To（可选）</label>
                    <input
                      type="email"
                      value={idnReplyTo}
                      onChange={(e) => setIdnReplyTo(e.target.value)}
                      placeholder="留空则回复到本发信地址"
                      className="w-full px-2.5 py-1.5 text-xs font-mono bg-white border border-[#D0D5DD] rounded-md"
                    />
                  </div>
                  <label className="inline-flex items-center gap-2 text-xs text-[#344054] pb-1.5 cursor-pointer">
                    <input
                      type="checkbox"
                      checked={idnIsDefault}
                      onChange={(e) => setIdnIsDefault(e.target.checked)}
                      className="rounded border-[#D0D5DD] text-[#1D4ED8]"
                    />
                    设为该账号默认发信身份
                  </label>
                </div>

                <div>
                  <label className="block text-[11px] font-medium text-[#344054] mb-1">邮件签名（可选）</label>
                  <textarea
                    rows={2}
                    value={idnSignature}
                    onChange={(e) => setIdnSignature(e.target.value)}
                    placeholder="发信或回复时自动附加的签名"
                    className="w-full px-2.5 py-1.5 text-xs bg-white border border-[#D0D5DD] rounded-md resize-y"
                  />
                </div>

                <div className="flex justify-end">
                  <button
                    type="submit"
                    className="px-3.5 py-1.5 text-xs font-medium text-white bg-[#1D4ED8] hover:bg-blue-800 rounded-lg cursor-pointer"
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
