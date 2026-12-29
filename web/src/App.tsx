import { useCallback, useEffect, useRef, useState } from 'react'
import { FileEdit, LogOut, Mail, Menu, PenSquare, RefreshCw, Search, Settings, X } from './icons'
import { api, ApiError } from './api'
import { ComposeModal } from './components/ComposeModal'
import { DraftList } from './components/DraftList'
import { LoginView } from './components/LoginView'
import { MessageList } from './components/MessageList'
import { MessageReader } from './components/MessageReader'
import { SettingsView } from './components/SettingsView'
import { Sidebar } from './components/Sidebar'
import { SyncAlertBanner } from './components/SyncAlertBanner'
import { ThemeToggle } from './components/ThemeToggle'
import type {
  AccountDTO,
  ActiveSelection,
  AuthMe,
  ComposeContextResponse,
  DraftDTO,
  MessageDetail,
  MessageSummary,
  NavTreeResponse,
  SendResultResponse,
} from './types'
import {
  buildMessageListParams,
  defaultComposeAccountId,
  isUnifiedViewSelected,
  selectionSubtitle,
} from './navigation'
import {
  REMOTE_STATUS_FILTER_OPTIONS,
  applyStateFilterToQuery,
  extractStateFilterFromQuery,
  getBatchRemoteActionState,
  getMessageRemoteActionState,
  hasInProgressRemoteRemoval,
} from './utils'

const PAGE_SIZE = 50
const MAX_REMOTE_POLL_ATTEMPTS = 10
const SEARCH_HINTS = ['account:', 'from:', 'to:', 'folder:', 'has:attachment', 'state:', 'after:', 'before:']

interface Toast {
  id: number
  text: string
  isError?: boolean
}

export default function App() {
  const [authState, setAuthState] = useState<'loading' | 'unauthenticated' | 'authenticated'>('loading')
  const [totpRequired, setTotpRequired] = useState(false)
  const [me, setMe] = useState<AuthMe | null>(null)

  const [page, setPage] = useState<'mail' | 'settings'>(() =>
    window.location.hash.startsWith('#/settings') ? 'settings' : 'mail',
  )
  const [nav, setNav] = useState<NavTreeResponse | null>(null)
  const [selection, setSelection] = useState<ActiveSelection>({
    kind: 'view',
    view: 'inbox',
    label: '收件箱',
  })

  const [searchInput, setSearchInput] = useState('')
  const [appliedQuery, setAppliedQuery] = useState('')
  const [searchFocused, setSearchFocused] = useState(false)
  const searchInputRef = useRef<HTMLInputElement>(null)

  const [messages, setMessages] = useState<MessageSummary[]>([])
  const [total, setTotal] = useState(0)
  const [offset, setOffset] = useState(0)
  const [loadingList, setLoadingList] = useState(false)

  const [selectedId, setSelectedId] = useState<string | null>(null)
  const selectedIdRef = useRef<string | null>(null)
  const listReqSeqRef = useRef(0)
  const detailReqSeqRef = useRef(0)
  const [activeMessage, setActiveMessage] = useState<MessageDetail | null>(null)
  const [loadingDetail, setLoadingDetail] = useState(false)
  const [checkedIds, setCheckedIds] = useState<Set<string>>(new Set())
  const [removingIds, setRemovingIds] = useState<Set<string>>(new Set())
  const removingIdsRef = useRef<Set<string>>(new Set())
  const [batchRemoving, setBatchRemoving] = useState(false)
  const batchRemovingRef = useRef(false)
  const remotePollCountRef = useRef(0)

  const [mobileNavOpen, setMobileNavOpen] = useState(false)
  const [mobileReaderOpen, setMobileReaderOpen] = useState(false)
  const [toast, setToast] = useState<Toast | null>(null)

  // M2 Compose & Drafts state
  const [accounts, setAccounts] = useState<AccountDTO[]>([])
  const [drafts, setDrafts] = useState<DraftDTO[]>([])
  const [loadingDrafts, setLoadingDrafts] = useState(false)
  const [composeOpen, setComposeOpen] = useState(false)
  const [composeDraft, setComposeDraft] = useState<DraftDTO | null>(null)
  const [composeContext, setComposeContext] = useState<ComposeContextResponse | null>(null)

  const notify = useCallback((text: string, isError = false) => {
    setToast({ id: Date.now(), text, isError })
  }, [])

  useEffect(() => {
    if (!toast) return
    const timer = setTimeout(() => setToast(null), 3500)
    return () => clearTimeout(timer)
  }, [toast])

  // Sync hash navigation (#/mail, #/settings, #/drafts/<id>) without ever mutating pathname (preserves /mail/ prefix).
  const openDraftFromHash = useCallback(async () => {
    const m = window.location.hash.match(/^#\/drafts\/([^/?#]+)/)
    if (!m) return
    const targetDraftId = decodeURIComponent(m[1])
    setPage('mail')
    setSelection({ kind: 'view', view: 'drafts', label: '草稿箱' })
    try {
      const res = await api.getDraft(targetDraftId)
      setComposeContext(null)
      setComposeDraft(res.draft)
      setComposeOpen(true)
    } catch (err) {
      notify(err instanceof ApiError ? err.message : '未找到目标草稿或已被发送', true)
    }
  }, [notify])

  useEffect(() => {
    const onHash = () => {
      if (window.location.hash.startsWith('#/settings')) {
        setPage('settings')
        return
      }
      setPage('mail')
      if (authState === 'authenticated' && window.location.hash.startsWith('#/drafts/')) {
        void openDraftFromHash()
      }
    }
    window.addEventListener('hashchange', onHash)
    return () => window.removeEventListener('hashchange', onHash)
  }, [authState, openDraftFromHash])

  useEffect(() => {
    if (authState === 'authenticated' && window.location.hash.startsWith('#/drafts/')) {
      void openDraftFromHash()
    }
  }, [authState, openDraftFromHash])

  const navigatePage = (next: 'mail' | 'settings') => {
    window.location.hash = next === 'settings' ? '#/settings' : '#/mail'
    setPage(next)
  }

  const onAuthenticated = useCallback((user: AuthMe) => {
    if (document.querySelector('base[data-mobile-login]')) {
      window.location.reload()
      return
    }
    setMe(user)
    setAuthState('authenticated')
  }, [])

  // Bootstrap authentication state.
  useEffect(() => {
    let cancelled = false
    api
      .me()
      .then((res) => {
        if (!cancelled) {
          onAuthenticated(res)
        }
      })
      .catch((err) => {
        if (!cancelled) {
          if (err instanceof ApiError && err.totpRequired) {
            setTotpRequired(true)
          }
          setAuthState('unauthenticated')
        }
      })
    return () => {
      cancelled = true
    }
  }, [onAuthenticated])

  const loadNav = useCallback(async () => {
    try {
      const res = await api.navTree()
      setNav(res)
    } catch (err) {
      if (err instanceof ApiError && err.status === 401) {
        setAuthState('unauthenticated')
      }
    }
  }, [])

  const loadAccounts = useCallback(async () => {
    try {
      const res = await api.listAccounts()
      setAccounts(res.accounts)
    } catch (err) {
      if (err instanceof ApiError && err.status === 401) {
        setAuthState('unauthenticated')
      }
    }
  }, [])

  const loadDrafts = useCallback(async () => {
    setLoadingDrafts(true)
    try {
      const res = await api.listDrafts()
      setDrafts(res.drafts)
    } catch (err) {
      if (err instanceof ApiError && err.status === 401) {
        setAuthState('unauthenticated')
      } else {
        notify(err instanceof ApiError ? err.message : '加载草稿箱失败', true)
      }
    } finally {
      setLoadingDrafts(false)
    }
  }, [notify])

  const loadMessages = useCallback(
    async (
      curSel: ActiveSelection,
      q: string,
      curOffset: number,
      options?: { silent?: boolean },
    ) => {
      const silent = Boolean(options?.silent)
      const seq = ++listReqSeqRef.current
      if (!silent) {
        setLoadingList(true)
      }
      try {
        const params = buildMessageListParams(curSel, {
          query: q,
          limit: PAGE_SIZE,
          offset: curOffset,
        })
        const res = await api.listMessages(params)
        if (seq !== listReqSeqRef.current) return
        setMessages(res.items)
        setTotal(res.total)
        if (silent) {
          const validIds = new Set(res.items.map((m) => m.id))
          setCheckedIds((prev) => {
            if (prev.size === 0) return prev
            let changed = false
            const next = new Set<string>()
            for (const id of prev) {
              if (validIds.has(id)) next.add(id)
              else changed = true
            }
            return changed ? next : prev
          })
        } else {
          setCheckedIds(new Set())
        }
      } catch (err) {
        if (seq !== listReqSeqRef.current) return
        if (err instanceof ApiError && err.status === 401) {
          setAuthState('unauthenticated')
        } else if (!silent) {
          notify(err instanceof ApiError ? err.message : '加载邮件列表失败', true)
        }
      } finally {
        if (seq === listReqSeqRef.current) {
          setLoadingList(false)
        }
      }
    },
    [notify],
  )

  const loadMessageDetail = useCallback(
    async (id: string, options?: { silent?: boolean }) => {
      const silent = Boolean(options?.silent)
      const seq = ++detailReqSeqRef.current
      if (!silent) {
        setLoadingDetail(true)
      }
      try {
        const res = await api.getMessage(id)
        if (seq !== detailReqSeqRef.current) return
        if (!silent || selectedIdRef.current === id) {
          setActiveMessage(res.message)
        }
      } catch (err) {
        if (seq !== detailReqSeqRef.current) return
        if (!silent) {
          notify(err instanceof ApiError ? err.message : '加载邮件详情失败', true)
        }
      } finally {
        if (seq === detailReqSeqRef.current) {
          setLoadingDetail(false)
        }
      }
    },
    [notify],
  )

  useEffect(() => {
    if (authState === 'authenticated') {
      void loadNav()
      void loadAccounts()
    }
  }, [authState, loadNav, loadAccounts])

  const isDraftsView = isUnifiedViewSelected(selection, 'drafts')

  useEffect(() => {
    if (authState === 'authenticated' && page === 'mail') {
      if (isDraftsView) {
        void loadDrafts()
      } else {
        void loadMessages(selection, appliedQuery, offset)
      }
    }
  }, [authState, page, isDraftsView, selection, appliedQuery, offset, loadMessages, loadDrafts])

  useEffect(() => {
    selectedIdRef.current = selectedId
  }, [selectedId])

  useEffect(() => {
    remotePollCountRef.current = 0
  }, [selection, appliedQuery, offset, selectedId])

  const hasInProgressRemoval = hasInProgressRemoteRemoval(messages, activeMessage)

  useEffect(() => {
    if (
      authState !== 'authenticated' ||
      page !== 'mail' ||
      isDraftsView ||
      !hasInProgressRemoval
    ) {
      return
    }
    let cancelled = false
    const timer = window.setInterval(() => {
      if (cancelled || document.hidden) return
      if (remotePollCountRef.current >= MAX_REMOTE_POLL_ATTEMPTS) {
        window.clearInterval(timer)
        return
      }
      remotePollCountRef.current += 1
      void loadNav()
      void loadMessages(selection, appliedQuery, offset, { silent: true })
      if (selectedIdRef.current) {
        void loadMessageDetail(selectedIdRef.current, { silent: true })
      }
    }, 3000)
    return () => {
      cancelled = true
      window.clearInterval(timer)
    }
  }, [
    authState,
    page,
    isDraftsView,
    hasInProgressRemoval,
    loadNav,
    loadMessages,
    loadMessageDetail,
    selection,
    appliedQuery,
    offset,
  ])

  const handleSelectMessage = useCallback(
    (id: string) => {
      selectedIdRef.current = id
      setSelectedId(id)
      setMobileReaderOpen(true)
      void loadMessageDetail(id)
    },
    [loadMessageDetail],
  )

  const refreshWorkspace = useCallback(async () => {
    if (isDraftsView) {
      await Promise.all([loadNav(), loadAccounts(), loadDrafts()])
      return
    }
    await Promise.all([loadNav(), loadAccounts(), loadMessages(selection, appliedQuery, offset)])
    if (selectedId) {
      await loadMessageDetail(selectedId)
    }
  }, [isDraftsView, loadNav, loadAccounts, loadDrafts, loadMessages, selection, appliedQuery, offset, selectedId, loadMessageDetail])

  const handleOpenComposeNew = useCallback(() => {
    setComposeDraft(null)
    setComposeContext(null)
    setComposeOpen(true)
  }, [])

  const handleOpenComposeFromMessage = useCallback(
    async (msg: MessageDetail, mode: 'reply' | 'reply_all' | 'forward') => {
      try {
        const ctx = await api.getComposeContext(msg.id, mode)
        setComposeDraft(null)
        setComposeContext(ctx)
        setComposeOpen(true)
      } catch (err) {
        notify(err instanceof ApiError ? err.message : '加载回复/转发上下文失败', true)
      }
    },
    [notify],
  )

  const handleOpenDraft = useCallback((d: DraftDTO) => {
    setComposeContext(null)
    setComposeDraft(d)
    setComposeOpen(true)
  }, [])

  const handleDeleteDraft = useCallback(
    async (d: DraftDTO) => {
      if (!window.confirm(`确认删除草稿「${d.subject || '(无主题)'}」？`)) return
      try {
        await api.deleteDraft(d.id)
        notify('已删除草稿')
        await Promise.all([loadNav(), loadDrafts()])
      } catch (err) {
        notify(err instanceof ApiError ? err.message : '删除草稿失败', true)
      }
    },
    [notify, loadNav, loadDrafts],
  )

  const handleSentSuccess = useCallback(
    async (res: SendResultResponse) => {
      notify(
        res.deduplicated
          ? `该邮件已发送过（已幂等去重，发件人：${res.from_address}）`
          : `邮件已通过 ${res.from_address} 发送并存入本地 Sent 归档`,
      )
      await refreshWorkspace()
    },
    [notify, refreshWorkspace],
  )

  const handleCopyToFolder = useCallback(
    async (msgId: string, folderPath: string) => {
      try {
        await api.copyToFolder(msgId, folderPath)
        notify(`已加入处理夹「${folderPath}」（保留线上状态与本地原件）`)
        await refreshWorkspace()
      } catch (err) {
        notify(err instanceof ApiError ? err.message : '加入处理夹失败', true)
      }
    },
    [notify, refreshWorkspace],
  )

  const handleRemoveFromFolder = useCallback(
    async (msgId: string, folderId: string, folderPath: string) => {
      try {
        await api.removeFromFolder(msgId, folderId)
        notify(`已从「${folderPath}」移除副本，本地归档原件保留完好`)
        await refreshWorkspace()
      } catch (err) {
        notify(err instanceof ApiError ? err.message : '移除处理夹副本失败', true)
      }
    },
    [notify, refreshWorkspace],
  )

  const handleRemoveRemote = useCallback(
    async (msgId: string, copyToFolder?: string) => {
      if (removingIdsRef.current.has(msgId)) return
      const targetMsg =
        (activeMessage && activeMessage.id === msgId ? activeMessage : null) ||
        messages.find((m) => m.id === msgId)
      const isRetry = targetMsg?.state === 'REMOTE_REMOVE_FAILED'

      removingIdsRef.current.add(msgId)
      setRemovingIds(new Set(removingIdsRef.current))
      try {
        const res = await api.archiveMessage(msgId, copyToFolder)
        setActiveMessage((prev) =>
          prev && prev.id === msgId
            ? { ...prev, state: res.state, inbox_active: res.inbox_active, remote_remove_error: '' }
            : prev,
        )
        setMessages((prev) =>
          prev.map((m) =>
            m.id === msgId
              ? { ...m, state: res.state, inbox_active: res.inbox_active, remote_remove_error: '' }
              : m,
          ),
        )
        remotePollCountRef.current = 0
        if (copyToFolder) {
          notify(
            copyToFolder === 'Collect'
              ? '已收藏并加入移出线上队列'
              : `已复制到「${copyToFolder}」并加入移出线上队列`,
          )
        } else {
          notify(isRetry ? '已重新加入移出线上队列' : '已加入移出线上队列')
        }
        await refreshWorkspace()
      } catch (err) {
        notify(err instanceof ApiError ? err.message : '移出线上操作失败', true)
      } finally {
        removingIdsRef.current.delete(msgId)
        setRemovingIds(new Set(removingIdsRef.current))
      }
    },
    [activeMessage, messages, notify, refreshWorkspace],
  )

  const handleBatchRemoveRemote = useCallback(
    async (copyToCollect: boolean) => {
      if (batchRemovingRef.current) return
      const checkedMessages = messages.filter((m) => checkedIds.has(m.id))
      const batchState = getBatchRemoteActionState(checkedMessages, false)
      if (!batchState.canExecute || batchState.actionableIds.length === 0) {
        notify(batchState.primaryTitle, false)
        return
      }
      batchRemovingRef.current = true
      setBatchRemoving(true)
      try {
        const res = await api.batchArchive(
          batchState.actionableIds,
          copyToCollect ? 'Collect' : undefined,
        )
        remotePollCountRef.current = 0
        const baseText = copyToCollect
          ? `已收藏并加入移出线上队列 ${res.archived.length} 封`
          : batchState.isRetryOnly
            ? `已重新加入移出线上队列 ${res.archived.length} 封`
            : `已加入移出线上队列 ${res.archived.length} 封`
        const skipText =
          batchState.skippedCount > 0 ? `（已跳过 ${batchState.skippedCount} 封无需移出邮件）` : ''
        const failText = res.failed.length > 0 ? `，失败 ${res.failed.length} 封` : ''
        notify(`${baseText}${skipText}${failText}`, res.failed.length > 0)
        await refreshWorkspace()
      } catch (err) {
        notify(err instanceof ApiError ? err.message : '批量移出线上失败', true)
      } finally {
        batchRemovingRef.current = false
        setBatchRemoving(false)
      }
    },
    [messages, checkedIds, notify, refreshWorkspace],
  )

  const handleToggleFlags = useCallback(
    async (msgId: string, flags: { is_read?: boolean; is_starred?: boolean }) => {
      try {
        const updated = await api.updateFlags(msgId, flags)
        setMessages((prev) =>
          prev.map((m) =>
            m.id === msgId ? { ...m, is_read: updated.is_read, is_starred: updated.is_starred } : m,
          ),
        )
        setActiveMessage((prev) =>
          prev && prev.id === msgId
            ? { ...prev, is_read: updated.is_read, is_starred: updated.is_starred }
            : prev,
        )
        void loadNav()
      } catch (err) {
        notify(err instanceof ApiError ? err.message : '更新状态失败', true)
      }
    },
    [loadNav, notify],
  )

  // Global keyboard shortcuts: `/` focus search, `n` compose, `r` reply, `a` reply all, `f` forward, `e` remove from remote inbox, `c` copy to Collect.
  useEffect(() => {
    if (authState !== 'authenticated' || page !== 'mail' || composeOpen) return
    const onKeyDown = (e: KeyboardEvent) => {
      const target = e.target as HTMLElement | null
      const typing =
        target &&
        (target.tagName === 'INPUT' ||
          target.tagName === 'TEXTAREA' ||
          target.tagName === 'SELECT' ||
          target.isContentEditable)

      if (e.key === '/' && !typing && !e.metaKey && !e.ctrlKey && !e.altKey) {
        e.preventDefault()
        searchInputRef.current?.focus()
        return
      }
      if (typing || e.metaKey || e.ctrlKey || e.altKey) return

      if (e.key === 'n') {
        e.preventDefault()
        handleOpenComposeNew()
      } else if (e.key === 'r' && activeMessage && !isDraftsView) {
        e.preventDefault()
        void handleOpenComposeFromMessage(activeMessage, 'reply')
      } else if (e.key === 'a' && activeMessage && !isDraftsView) {
        e.preventDefault()
        void handleOpenComposeFromMessage(activeMessage, 'reply_all')
      } else if (e.key === 'f' && activeMessage && !isDraftsView) {
        e.preventDefault()
        void handleOpenComposeFromMessage(activeMessage, 'forward')
      } else if (
        e.key === 'e' &&
        activeMessage &&
        !isDraftsView &&
        getMessageRemoteActionState(activeMessage, removingIds.has(activeMessage.id)).shortcutEEnabled
      ) {
        e.preventDefault()
        void handleRemoveRemote(activeMessage.id)
      } else if (e.key === 'c' && activeMessage && !isDraftsView) {
        e.preventDefault()
        void handleCopyToFolder(activeMessage.id, 'Collect')
      }
    }
    window.addEventListener('keydown', onKeyDown)
    return () => window.removeEventListener('keydown', onKeyDown)
  }, [
    authState,
    page,
    composeOpen,
    isDraftsView,
    activeMessage,
    removingIds,
    handleOpenComposeNew,
    handleOpenComposeFromMessage,
    handleRemoveRemote,
    handleCopyToFolder,
  ])

  const handleLogout = async () => {
    await api.logout()
    setMe(null)
    setActiveMessage(null)
    setSelectedId(null)
    setAuthState('unauthenticated')
  }

  if (authState === 'loading') {
    return (
      <div className="h-full flex items-center justify-center bg-ds-canvas text-sm text-ds-ink-secondary">
        正在检查会话...
      </div>
    )
  }

  if (authState === 'unauthenticated') {
    return (
      <LoginView
        totpRequired={totpRequired}
        onSuccess={onAuthenticated}
      />
    )
  }

  return (
    <div className="h-full flex flex-col bg-ds-canvas text-ds-ink overflow-hidden">
      {/* Top Global Header Bar */}
      <header className="h-13 px-2.5 sm:px-4 bg-ds-surface border-b border-ds-border flex items-center justify-between gap-2 sm:gap-3 shrink-0 z-20">
        <div className="flex items-center gap-1.5 sm:gap-2 shrink-0">
          {page === 'mail' && (
            <button
              type="button"
              onClick={() => setMobileNavOpen((v) => !v)}
              className="lg:hidden p-1.5 text-ds-ink-secondary hover:bg-ds-subtle rounded-[var(--ds-radius-sm)] cursor-pointer"
              aria-label="切换导航栏"
            >
              <Menu className="w-5 h-5" />
            </button>
          )}
          <button
            type="button"
            onClick={() => navigatePage('mail')}
            className="flex items-center gap-2 cursor-pointer"
          >
            <div className="w-7 h-7 rounded-[var(--ds-radius-xs)] bg-ds-brand-fill text-ds-on-fill flex items-center justify-center">
              <Mail className="w-4 h-4" />
            </div>
            <span className="hidden sm:inline font-semibold text-sm text-ds-ink tracking-tight">LetterRoost</span>
          </button>
          <a href="./source.tar.gz" download className="hidden sm:inline text-xs text-ds-ink-secondary hover:text-ds-brand underline">源码</a>
        </div>

        {/* Unified Structured Search Bar */}
        {page === 'mail' && (
          <div className="relative flex-1 min-w-0 max-w-2xl">
            <form
              onSubmit={(e) => {
                e.preventDefault()
                setOffset(0)
                setAppliedQuery(searchInput)
                setSearchFocused(false)
              }}
              className="relative"
            >
              <Search className="w-4 h-4 text-ds-ink-tertiary absolute left-3 top-2.5" />
              <input
                ref={searchInputRef}
                type="text"
                value={searchInput}
                onFocus={() => setSearchFocused(true)}
                onBlur={() => setTimeout(() => setSearchFocused(false), 180)}
                onChange={(e) => setSearchInput(e.target.value)}
                placeholder="全文检索或筛选：account: from: to: folder: has:attachment after:2026-12-01（按 / 聚焦）"
                className="w-full pl-9 pr-14 py-1.5 text-sm bg-ds-subtle text-ds-ink placeholder:text-ds-ink-tertiary border border-ds-border-strong rounded-[var(--ds-radius-sm)] focus:bg-ds-surface focus:outline-none focus:border-ds-border-focus"
              />
              {searchInput && (
                <button
                  type="button"
                  onClick={() => {
                    setSearchInput('')
                    setAppliedQuery('')
                    setOffset(0)
                  }}
                  className="absolute right-2.5 top-2 p-0.5 text-ds-ink-tertiary hover:text-ds-ink cursor-pointer"
                  title="清空搜索"
                >
                  <X className="w-4 h-4" />
                </button>
              )}
            </form>

            {searchFocused && (
              <div className="absolute left-0 right-0 mt-1 bg-ds-elevated border border-ds-border-strong rounded-[var(--ds-radius-lg)] shadow-lg p-2.5 z-30 space-y-2">
                <div className="flex items-center flex-wrap gap-1.5">
                  <span className="text-[11px] text-ds-ink-secondary mr-1">结构化筛选：</span>
                  {SEARCH_HINTS.map((hint) => (
                    <button
                      key={hint}
                      type="button"
                      onMouseDown={(e) => {
                        e.preventDefault()
                        setSearchInput((prev) => (prev ? `${prev.trim()} ${hint}` : hint))
                        searchInputRef.current?.focus()
                      }}
                      className="px-1.5 py-0.5 text-[11px] font-mono bg-ds-subtle text-ds-ink hover:bg-ds-brand-soft hover:text-ds-brand rounded-[var(--ds-radius-xs)] cursor-pointer"
                    >
                      {hint}
                    </button>
                  ))}
                </div>
                <div className="flex items-center flex-wrap gap-1.5 pt-1.5 border-t border-ds-border">
                  <span className="text-[11px] text-ds-ink-secondary mr-1">远端状态：</span>
                  {REMOTE_STATUS_FILTER_OPTIONS.map((opt) => {
                    const activeState = extractStateFilterFromQuery(searchInput)
                    const active = activeState === opt.value
                    return (
                      <button
                        key={opt.value}
                        type="button"
                        title={opt.description}
                        onMouseDown={(e) => {
                          e.preventDefault()
                          const nextQuery = applyStateFilterToQuery(
                            searchInput,
                            active ? '' : opt.value,
                          )
                          setSearchInput(nextQuery)
                          setAppliedQuery(nextQuery)
                          setOffset(0)
                          setSearchFocused(false)
                        }}
                        className={`px-2 py-0.5 text-[11px] rounded-[var(--ds-radius-xs)] border cursor-pointer transition-colors ${
                          active
                            ? 'bg-ds-brand-soft text-ds-brand border-ds-brand/30 font-medium'
                            : 'bg-ds-subtle text-ds-ink-secondary border-ds-border hover:bg-ds-brand-soft hover:text-ds-brand'
                        }`}
                      >
                        {opt.label}
                      </button>
                    )
                  })}
                  {extractStateFilterFromQuery(searchInput) && (
                    <button
                      type="button"
                      onMouseDown={(e) => {
                        e.preventDefault()
                        const nextQuery = applyStateFilterToQuery(searchInput, '')
                        setSearchInput(nextQuery)
                        setAppliedQuery(nextQuery)
                        setOffset(0)
                        setSearchFocused(false)
                      }}
                      className="px-1.5 py-0.5 text-[11px] text-ds-ink-secondary hover:text-ds-ink cursor-pointer"
                    >
                      清除状态
                    </button>
                  )}
                </div>
              </div>
            )}
          </div>
        )}

        {/* Right Controls */}
        <div className="flex items-center gap-1 sm:gap-1.5 shrink-0">
          {page === 'mail' && (
            <>
              <button
                type="button"
                onClick={handleOpenComposeNew}
                title="撰写新邮件（快捷键 n）"
                aria-label="写邮件"
                className="inline-flex items-center gap-1.5 px-2 sm:px-3 py-1.5 text-xs font-semibold text-ds-on-fill bg-ds-brand-fill hover:bg-ds-brand-hover rounded-[var(--ds-radius-sm)] transition-colors cursor-pointer"
              >
                <PenSquare className="w-3.5 h-3.5" />
                <span className="hidden sm:inline">写邮件</span>
              </button>
              <button
                type="button"
                onClick={() => void refreshWorkspace()}
                title="刷新列表与计数"
                className="p-1.5 sm:p-2 text-ds-ink-secondary hover:text-ds-ink hover:bg-ds-subtle rounded-[var(--ds-radius-sm)] cursor-pointer"
              >
                <RefreshCw className="w-4 h-4" />
              </button>
            </>
          )}
          <div className="hidden sm:flex">
            <ThemeToggle compact />
          </div>
          <button
            type="button"
            onClick={() => navigatePage(page === 'settings' ? 'mail' : 'settings')}
            className={`inline-flex items-center gap-1.5 px-2 sm:px-2.5 py-1.5 text-xs font-medium rounded-[var(--ds-radius-sm)] transition-colors cursor-pointer ${
              page === 'settings'
                ? 'bg-ds-brand-soft text-ds-brand'
                : 'text-ds-ink-secondary hover:text-ds-ink hover:bg-ds-subtle'
            }`}
          >
            <Settings className="w-4 h-4" />
            <span className="hidden sm:inline">{page === 'settings' ? '返回邮件' : '设置'}</span>
          </button>
          <button
            type="button"
            onClick={() => void handleLogout()}
            title={`退出登录 (${me?.username || 'admin'})`}
            className="p-1.5 sm:p-2 text-ds-ink-secondary hover:text-ds-danger hover:bg-ds-danger-soft rounded-[var(--ds-radius-sm)] cursor-pointer"
          >
            <LogOut className="w-4 h-4" />
          </button>
        </div>
      </header>

      {page === 'mail' && (
        <SyncAlertBanner
          accounts={nav?.accounts}
          onRetryAccount={async (accId, accName) => {
            try {
              await api.syncAccount(accId)
              notify(`已触发「${accName}」立即同步`)
              setTimeout(() => void loadNav(), 1200)
            } catch (err) {
              notify(err instanceof ApiError ? err.message : '触发同步失败', true)
            }
          }}
          onOpenSettings={() => navigatePage('settings')}
        />
      )}

      {/* Main Content Area */}
      <main className="flex-1 min-h-0 flex relative">
        {page === 'settings' ? (
          <div className="flex-1 min-w-0">
            <SettingsView
              onNotify={notify}
              onDataChanged={() => {
                void loadNav()
                void loadAccounts()
              }}
            />
          </div>
        ) : (
          <>
            {/* Desktop Left Rail & Mobile Drawer */}
            <div
              className={`${
                mobileNavOpen ? 'fixed inset-y-13 left-0 z-30 w-64 shadow-xl' : 'hidden'
              } lg:static lg:block lg:w-60 xl:w-64 shrink-0 h-full`}
            >
              <Sidebar
                nav={nav}
                selection={selection}
                onSelect={(sel) => {
                  setSelection(sel)
                  setOffset(0)
                  setMobileNavOpen(false)
                  setMobileReaderOpen(false)
                }}
                onCreateFolder={async (p) => {
                  try {
                    await api.createFolder(p)
                    notify(`已创建处理夹「${p}」`)
                    await loadNav()
                  } catch (err) {
                    notify(err instanceof ApiError ? err.message : '建夹失败', true)
                  }
                }}
                onRenameFolder={async (id, newPath) => {
                  try {
                    await api.renameFolder(id, newPath)
                    notify(`已重命名为「${newPath}」`)
                    await refreshWorkspace()
                  } catch (err) {
                    notify(err instanceof ApiError ? err.message : '重命名失败', true)
                  }
                }}
                onDeleteFolder={async (id, p) => {
                  try {
                    await api.deleteFolder(id)
                    notify(`已删除处理夹「${p}」（本地归档原件保留完好）`)
                    if (selection.kind === 'folder' && selection.folderPath === p) {
                      setSelection({ kind: 'view', view: 'inbox', label: '收件箱' })
                    }
                    await refreshWorkspace()
                  } catch (err) {
                    notify(err instanceof ApiError ? err.message : '删除处理夹失败', true)
                  }
                }}
                onSyncAccount={async (accId, accName) => {
                  try {
                    await api.syncAccount(accId)
                    notify(`已触发「${accName}」立即同步`)
                    setTimeout(() => void loadNav(), 1200)
                  } catch (err) {
                    notify(err instanceof ApiError ? err.message : '触发同步失败', true)
                  }
                }}
              />
            </div>

            {mobileNavOpen && (
              <div
                className="fixed inset-0 top-13 bg-ds-scrim z-20 lg:hidden"
                onClick={() => setMobileNavOpen(false)}
              />
            )}

            {/* Middle Pane: Drafts List OR Message List */}
            <div
              className={`${
                mobileReaderOpen && !isDraftsView ? 'hidden lg:block' : 'block'
              } w-full lg:w-[340px] xl:w-[380px] shrink-0 h-full`}
            >
              {isDraftsView ? (
                <DraftList
                  drafts={drafts}
                  loading={loadingDrafts}
                  activeDraftId={composeOpen ? composeDraft?.id ?? null : null}
                  onOpenDraft={handleOpenDraft}
                  onDeleteDraft={handleDeleteDraft}
                  onComposeNew={handleOpenComposeNew}
                />
              ) : (
                <MessageList
                  title={appliedQuery ? `搜索：${appliedQuery}` : selection.label}
                  subtitle={appliedQuery ? undefined : selectionSubtitle(selection)}
                  messages={messages}
                  total={total}
                  limit={PAGE_SIZE}
                  offset={offset}
                  loading={loadingList}
                  batchRemoving={batchRemoving}
                  selectedId={selectedId}
                  checkedIds={checkedIds}
                  onSelectMessage={handleSelectMessage}
                  onToggleCheck={(id) => {
                    setCheckedIds((prev) => {
                      const next = new Set(prev)
                      if (next.has(id)) next.delete(id)
                      else next.add(id)
                      return next
                    })
                  }}
                  onToggleCheckAll={() => {
                    setCheckedIds((prev) => {
                      if (messages.length > 0 && messages.every((m) => prev.has(m.id))) {
                        return new Set()
                      }
                      return new Set(messages.map((m) => m.id))
                    })
                  }}
                  onClearChecked={() => setCheckedIds(new Set())}
                  onBatchRemoveRemote={handleBatchRemoveRemote}
                  onToggleStar={async (m) => handleToggleFlags(m.id, { is_starred: !m.is_starred })}
                  onPageChange={(nextOffset) => setOffset(nextOffset)}
                />
              )}
            </div>

            {/* Right Pane: Drafts Prompt OR Sandboxed Message Reader */}
            <div className={`${mobileReaderOpen && !isDraftsView ? 'block' : 'hidden lg:block'} flex-1 min-w-0 h-full`}>
              {isDraftsView ? (
                <div className="h-full flex flex-col items-center justify-center bg-ds-canvas px-6 text-center">
                  <div className="w-12 h-12 rounded-[var(--ds-radius-lg)] bg-ds-surface border border-ds-border flex items-center justify-center text-ds-ink-secondary mb-3">
                    <FileEdit className="w-6 h-6" />
                  </div>
                  <p className="text-sm font-medium text-ds-ink">点击左侧草稿继续编辑或发送</p>
                  <button
                    type="button"
                    onClick={handleOpenComposeNew}
                    className="mt-4 inline-flex items-center gap-1.5 px-4 py-2 text-xs font-semibold text-ds-on-fill bg-ds-brand-fill hover:bg-ds-brand-hover rounded-[var(--ds-radius-sm)] cursor-pointer"
                  >
                    <PenSquare className="w-3.5 h-3.5" />
                    撰写新邮件
                  </button>
                </div>
              ) : (
                <MessageReader
                  message={activeMessage}
                  loading={loadingDetail}
                  removing={Boolean(activeMessage && removingIds.has(activeMessage.id))}
                  folders={nav?.folders ?? []}
                  onBackMobile={() => setMobileReaderOpen(false)}
                  onReply={(m) => void handleOpenComposeFromMessage(m, 'reply')}
                  onReplyAll={(m) => void handleOpenComposeFromMessage(m, 'reply_all')}
                  onForward={(m) => void handleOpenComposeFromMessage(m, 'forward')}
                  onCopyToFolder={handleCopyToFolder}
                  onRemoveFromFolder={handleRemoveFromFolder}
                  onRemoveRemote={handleRemoveRemote}
                  onToggleFlags={handleToggleFlags}
                  onSelectThreadMessage={handleSelectMessage}
                />
              )}
            </div>
          </>
        )}
      </main>

      {/* Compose / Reply / Forward / Draft Modal */}
      <ComposeModal
        open={composeOpen}
        accounts={accounts}
        initialDraft={composeDraft}
        initialContext={composeContext}
        defaultAccountId={defaultComposeAccountId(selection, activeMessage?.account_id)}
        onClose={() => {
          setComposeOpen(false)
          setComposeDraft(null)
          setComposeContext(null)
        }}
        onDraftChanged={() => {
          void loadNav()
          if (isDraftsView) {
            void loadDrafts()
          }
        }}
        onSent={(res) => void handleSentSuccess(res)}
        onNotify={notify}
      />

      {/* Subtle Toast Banner */}
      {toast && (
        <div
          role="status"
          className={`fixed bottom-4 right-4 z-50 px-4 py-2.5 rounded-[var(--ds-radius-md)] text-xs font-medium shadow-lg border ${
            toast.isError
              ? 'bg-ds-danger-fill text-ds-on-fill border-ds-danger'
              : 'bg-ds-elevated text-ds-ink border-ds-border-strong'
          }`}
        >
          {toast.text}
        </div>
      )}
    </div>
  )
}
