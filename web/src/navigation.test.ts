import assert from 'node:assert/strict'
import { describe, it } from 'node:test'
import {
  EMPTY_QUICK_FILTERS,
  buildMessageListParams,
  defaultComposeAccountId,
  hasActiveQuickFilters,
  isAccountArchiveSelected,
  isAccountMonthSelected,
  isArchiveSentAccountSelected,
  isArchiveSentRootSelected,
  isFolderSelected,
  isUnifiedViewSelected,
  makeArchiveSentSelection,
  parseRouteHash,
  selectionSubtitle,
  type UnifiedViewKey,
} from './navigation.ts'
import type { ActiveSelection } from './types.ts'

describe('Sidebar Sent tree navigation helpers', () => {
  it('builds Archive-sibling Sent selections for root and per-account items', () => {
    assert.deepEqual(makeArchiveSentSelection(), {
      kind: 'sent',
      label: '已发送',
    })

    assert.deepEqual(makeArchiveSentSelection({ id: 'acc_personal', name: 'Personal A' }), {
      kind: 'sent',
      accountId: 'acc_personal',
      accountName: 'Personal A',
      label: '已发送 / Personal A',
    })
  })

  it('builds /api/messages query params across all ActiveSelection branches and search combinations', () => {
    const unifiedSent: ActiveSelection = { kind: 'view', view: 'sent', label: '已发送' }
    assert.deepEqual(buildMessageListParams(unifiedSent, { limit: 50, offset: 0 }), {
      limit: 50,
      offset: 0,
      q: undefined,
      view: 'sent',
    })

    const archiveSentAll = makeArchiveSentSelection()
    assert.deepEqual(buildMessageListParams(archiveSentAll, { limit: 50, offset: 50, query: '   ' }), {
      limit: 50,
      offset: 50,
      q: undefined,
      view: 'sent',
    })
    assert.equal('account_id' in buildMessageListParams(archiveSentAll, { limit: 50, offset: 0 }), false)

    const archiveSentAcc = makeArchiveSentSelection({ id: 'acc_work', name: 'Work B' })
    assert.deepEqual(
      buildMessageListParams(archiveSentAcc, { limit: 50, offset: 0, query: '  quarterly report  ' }),
      {
        limit: 50,
        offset: 0,
        q: 'quarterly report',
        view: 'sent',
        account_id: 'acc_work',
      },
    )

    const accountRoot: ActiveSelection = {
      kind: 'account',
      accountId: 'acc_personal',
      accountName: 'Personal A',
      label: 'Personal A',
    }
    assert.deepEqual(buildMessageListParams(accountRoot, { limit: 50, offset: 0 }), {
      limit: 50,
      offset: 0,
      q: undefined,
      account_id: 'acc_personal',
    })

    const accountMonth: ActiveSelection = {
      kind: 'account',
      accountId: 'acc_personal',
      accountName: 'Personal A',
      month: '2026-12',
      label: 'Personal A / 2026-12',
    }
    assert.deepEqual(buildMessageListParams(accountMonth, { limit: 25, offset: 25, query: 'receipt' }), {
      limit: 25,
      offset: 25,
      q: 'receipt',
      account_id: 'acc_personal',
      month: '2026-12',
    })

    const folderSel: ActiveSelection = {
      kind: 'folder',
      folderPath: 'Collect',
      label: 'Collect',
    }
    assert.deepEqual(buildMessageListParams(folderSel, { limit: 50, offset: 0, query: 'from:alice@example.test' }), {
      limit: 50,
      offset: 0,
      q: 'from:alice@example.test',
      folder: 'Collect',
    })
  })

  it('computes accurate subtitles for all selection types', () => {
    assert.match(selectionSubtitle({ kind: 'view', view: 'inbox', label: '收件箱' }), /待处理/)
    assert.match(selectionSubtitle({ kind: 'view', view: 'all', label: '全部邮件' }), /全部本地邮件/)
    assert.match(selectionSubtitle({ kind: 'view', view: 'sent', label: '已发送' }), /已发送邮件/)
    assert.match(selectionSubtitle({ kind: 'view', view: 'legacy_temp', label: '历史临时归档' }), /历史迁移/)
    assert.equal(selectionSubtitle({ kind: 'view', view: 'starred', label: '星标邮件' }), '')
    assert.equal(selectionSubtitle({ kind: 'view', view: 'drafts', label: '草稿箱' }), '')
    assert.match(selectionSubtitle({ kind: 'folder', folderPath: 'Collect', label: 'Collect' }), /文件夹/)
    assert.match(
      selectionSubtitle({
        kind: 'account',
        accountId: 'acc_personal',
        accountName: 'Personal A',
        label: 'Personal A',
      }),
      /本地按月归档/,
    )
    assert.match(selectionSubtitle(makeArchiveSentSelection()), /全部已发送邮件/)
    assert.match(
      selectionSubtitle(makeArchiveSentSelection({ id: 'acc_work', name: 'Work B' })),
      /该邮箱已发送邮件/,
    )
  })

  it('resolves defaultComposeAccountId for account and per-account Sent selections', () => {
    const accountSel: ActiveSelection = {
      kind: 'account',
      accountId: 'acc_personal',
      accountName: 'Personal A',
      label: 'Personal A',
    }
    assert.equal(defaultComposeAccountId(accountSel, 'acc_other'), 'acc_personal')

    const accountMonthSel: ActiveSelection = {
      ...accountSel,
      month: '2026-12',
      label: 'Personal A / 2026-12',
    }
    assert.equal(defaultComposeAccountId(accountMonthSel, 'acc_other'), 'acc_personal')

    const sentAccSel = makeArchiveSentSelection({ id: 'acc_work', name: 'Work B' })
    assert.equal(defaultComposeAccountId(sentAccSel, 'acc_other'), 'acc_work')
    assert.equal(defaultComposeAccountId(sentAccSel, undefined), 'acc_work')

    const sentRootSel = makeArchiveSentSelection()
    assert.equal(defaultComposeAccountId(sentRootSel, 'acc_active'), 'acc_active')
    assert.equal(defaultComposeAccountId(sentRootSel, undefined), undefined)

    const unifiedSentSel: ActiveSelection = { kind: 'view', view: 'sent', label: '已发送' }
    assert.equal(defaultComposeAccountId(unifiedSentSel, 'acc_active'), 'acc_active')

    const folderSel: ActiveSelection = { kind: 'folder', folderPath: 'Collect', label: 'Collect' }
    assert.equal(defaultComposeAccountId(folderSel, 'acc_active'), 'acc_active')
  })

  it('guarantees strictly single-item highlight across Unified Views, Folders, Monthly Archives, and Sent Tree', () => {
    const unifiedViews: UnifiedViewKey[] = ['inbox', 'starred', 'drafts', 'sent', 'all', 'legacy_temp']
    const folders = ['Collect', 'Finance/Invoice']
    const accounts = [
      { id: 'acc_personal', name: 'Personal A', months: ['2026-12', '2026-11'] },
      { id: 'acc_work', name: 'Work B', months: ['2026-12'] },
    ]

    const countHighlightedItems = (sel: ActiveSelection): string[] => {
      const active: string[] = []
      for (const v of unifiedViews) {
        if (isUnifiedViewSelected(sel, v)) active.push(`view:${v}`)
      }
      for (const fp of folders) {
        if (isFolderSelected(sel, fp)) active.push(`folder:${fp}`)
      }
      for (const acc of accounts) {
        if (isAccountArchiveSelected(sel, acc.id)) active.push(`account:${acc.id}`)
        for (const ym of acc.months) {
          if (isAccountMonthSelected(sel, acc.id, ym)) active.push(`account:${acc.id}:${ym}`)
        }
      }
      if (isArchiveSentRootSelected(sel)) active.push('archive-sent:root')
      for (const acc of accounts) {
        if (isArchiveSentAccountSelected(sel, acc.id)) active.push(`archive-sent:${acc.id}`)
      }
      return active
    }

    const cases: Array<{ selection: ActiveSelection; expected: string }> = [
      { selection: { kind: 'view', view: 'inbox', label: '收件箱' }, expected: 'view:inbox' },
      { selection: { kind: 'view', view: 'sent', label: '已发送' }, expected: 'view:sent' },
      { selection: { kind: 'folder', folderPath: 'Collect', label: 'Collect' }, expected: 'folder:Collect' },
      {
        selection: { kind: 'account', accountId: 'acc_personal', accountName: 'Personal A', label: 'Personal A' },
        expected: 'account:acc_personal',
      },
      {
        selection: {
          kind: 'account',
          accountId: 'acc_personal',
          accountName: 'Personal A',
          month: '2026-12',
          label: 'Personal A / 2026-12',
        },
        expected: 'account:acc_personal:2026-12',
      },
      { selection: makeArchiveSentSelection(), expected: 'archive-sent:root' },
      {
        selection: makeArchiveSentSelection({ id: 'acc_personal', name: 'Personal A' }),
        expected: 'archive-sent:acc_personal',
      },
      {
        selection: makeArchiveSentSelection({ id: 'acc_work', name: 'Work B' }),
        expected: 'archive-sent:acc_work',
      },
    ]

    for (const tc of cases) {
      assert.deepEqual(countHighlightedItems(tc.selection), [tc.expected])
    }
  })

  it('maps QuickFilterBar state cleanly to server /api/messages query params', () => {
    assert.equal(hasActiveQuickFilters(EMPTY_QUICK_FILTERS), false)

    const inbox: ActiveSelection = { kind: 'view', view: 'inbox', label: '收件箱' }
    assert.deepEqual(
      buildMessageListParams(inbox, {
        limit: 50,
        offset: 0,
        quickFilters: { unreadOnly: true, starredOnly: false, hasAttachment: true },
      }),
      {
        limit: 50,
        offset: 0,
        q: undefined,
        view: 'inbox',
        unread_only: '1',
        has_attachment: '1',
      },
    )

    const folder: ActiveSelection = { kind: 'folder', folderPath: 'Collect', label: 'Collect' }
    assert.deepEqual(
      buildMessageListParams(folder, {
        limit: 50,
        offset: 0,
        quickFilters: { unreadOnly: true, starredOnly: true, hasAttachment: false },
      }),
      {
        limit: 50,
        offset: 0,
        q: undefined,
        folder: 'Collect',
        unread_only: '1',
        view: 'starred',
      },
    )
  })

  it('parses both #/settings/security and #settings/security hash formats and redirects legacy mcp tab', () => {
    assert.deepEqual(parseRouteHash('#/settings/security'), { page: 'settings', tab: 'security' })
    assert.deepEqual(parseRouteHash('#settings/security'), { page: 'settings', tab: 'security' })
    assert.deepEqual(parseRouteHash('#/settings/mcp'), { page: 'settings', tab: 'security' })
    assert.deepEqual(parseRouteHash('#settings/webhooks'), { page: 'settings', tab: 'webhooks' })
    assert.deepEqual(parseRouteHash('#/settings/rules'), { page: 'settings', tab: 'rules' })
    assert.deepEqual(parseRouteHash('#/settings'), { page: 'settings', tab: 'accounts' })
    assert.deepEqual(parseRouteHash('#/drafts/drf_123'), { page: 'mail', draftId: 'drf_123' })
    assert.deepEqual(parseRouteHash('#/mail'), { page: 'mail' })
    assert.deepEqual(parseRouteHash(''), { page: 'mail' })
  })
})
