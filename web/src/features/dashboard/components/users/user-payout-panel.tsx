
import { HandCoins, Loader2, Send } from 'lucide-react'
import { useMemo, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { toast } from 'sonner'

import { ConfirmDialog } from '@/components/confirm-dialog'
import { Button } from '@/components/ui/button'
import { Checkbox } from '@/components/ui/checkbox'
import { IconBadge } from '@/components/ui/icon-badge'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Skeleton } from '@/components/ui/skeleton'
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from '@/components/ui/table'
import { allocatePayout } from '@/features/dashboard/lib/payout'
import type { QuotaDataItem } from '@/features/dashboard/types'
import { adjustUserQuota, searchUsers } from '@/features/users/api'
import { toIntlLocale } from '@/i18n/languages'
import { getCurrencyDisplay, getCurrencyLabel } from '@/lib/currency'
import {
  formatPercentOneDecimal,
  formatQuota,
  parseQuotaFromDollars,
} from '@/lib/format'
import { cn } from '@/lib/utils'

export function UserPayoutPanel(props: {
  data: QuotaDataItem[]
  limit: number
  loading: boolean
}) {
  const { t, i18n } = useTranslation()
  const locale = toIntlLocale(i18n.resolvedLanguage || i18n.language)
  const [amount, setAmount] = useState('')
  const [excluded, setExcluded] = useState<Set<string>>(() => new Set())
  const [confirmOpen, setConfirmOpen] = useState(false)
  const [processing, setProcessing] = useState(false)

  const tokensOnly = getCurrencyDisplay().meta.kind === 'tokens'
  const currencyLabel = getCurrencyLabel()
  const totalQuota = Math.max(
    0,
    parseQuotaFromDollars(Number.parseFloat(amount) || 0)
  )
  const shares = useMemo(
    () => allocatePayout(totalQuota, props.data, props.limit),
    [totalQuota, props.data, props.limit]
  )
  const selected = shares.filter(
    (s) => !excluded.has(s.username) && s.amount > 0
  )
  const toSend = selected.reduce((sum, s) => sum + s.amount, 0)
  const unsent = totalQuota - toSend
  const excludedCount = shares.filter((s) => excluded.has(s.username)).length

  const setChecked = (usernames: string[], checked: boolean) =>
    setExcluded((prev) => {
      const next = new Set(prev)
      for (const name of usernames) {
        if (checked) next.delete(name)
        else next.add(name)
      }
      return next
    })

  const handlePayout = async () => {
    setProcessing(true)
    let sent = 0
    const failed: string[] = []
    // Sequential: each call is an audited balance change, and a failure must
    // not hide which users were already paid.
    for (const share of selected) {
      try {
        const found = await searchUsers({
          keyword: share.username,
          page_size: 100,
        })
        const user = found.data?.items.find(
          (u) => u.username === share.username
        )
        const result = user
          ? await adjustUserQuota({
              id: user.id,
              action: 'add_quota',
              mode: 'add',
              value: share.amount,
            })
          : undefined
        if (result?.success) sent += 1
        else failed.push(share.username)
      } catch {
        failed.push(share.username)
      }
    }
    setProcessing(false)
    setConfirmOpen(false)
    if (sent > 0) toast.success(t('Sent to {{count}} users', { count: sent }))
    if (failed.length > 0) {
      toast.error(
        t('Payout failed for: {{names}}', { names: failed.join(', ') })
      )
      return
    }
    setAmount('')
  }

  return (
    <div className='overflow-hidden rounded-lg border'>
      <div className='flex w-full items-center gap-2 border-b px-3 py-2 sm:px-5 sm:py-3'>
        <IconBadge tone='success' size='sm'>
          <HandCoins />
        </IconBadge>
        <div className='text-sm font-semibold'>{t('Payout')}</div>
      </div>

      <div className='space-y-4 p-3 sm:p-5'>
        <div className='flex flex-col gap-2 sm:flex-row sm:items-end'>
          <div className='grid flex-1 gap-1.5'>
            <Label htmlFor='user-payout-total'>
              {t('Total payout amount')} ({currencyLabel})
            </Label>
            <Input
              id='user-payout-total'
              type='number'
              min={0}
              step={tokensOnly ? 1 : 0.000001}
              value={amount}
              onChange={(e) => setAmount(e.target.value)}
              placeholder={
                tokensOnly
                  ? t('Enter amount in tokens')
                  : t('Enter amount in {{currency}}', {
                      currency: currencyLabel,
                    })
              }
              disabled={processing}
            />
          </div>
          <Button
            onClick={() => setConfirmOpen(true)}
            disabled={processing || selected.length === 0}
            className='gap-2'
          >
            <Send aria-hidden='true' />
            {t('Send payout')}
          </Button>
        </div>
        <p className='text-muted-foreground text-xs'>
          {t(
            'The total is split by each user’s share in the consumption ranking above. Unchecked users are skipped, and their share is not redistributed.'
          )}
        </p>

        {props.loading ? (
          <Skeleton className='h-40 w-full' />
        ) : (
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead className='w-10'>
                  <Checkbox
                    checked={shares.length > 0 && excludedCount === 0}
                    indeterminate={
                      excludedCount > 0 && excludedCount < shares.length
                    }
                    onCheckedChange={(checked) =>
                      setChecked(
                        shares.map((s) => s.username),
                        checked
                      )
                    }
                    disabled={processing || shares.length === 0}
                    aria-label={t('Select all')}
                  />
                </TableHead>
                <TableHead className='w-14'>{t('Rank')}</TableHead>
                <TableHead>{t('Username')}</TableHead>
                <TableHead className='text-right'>{t('Consumption')}</TableHead>
                <TableHead className='text-right'>{t('Share')}</TableHead>
                <TableHead className='text-right'>{t('Amount')}</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {shares.length === 0 && (
                <TableRow>
                  <TableCell
                    colSpan={6}
                    className='text-muted-foreground h-20 text-center'
                  >
                    {t('No data available')}
                  </TableCell>
                </TableRow>
              )}
              {shares.map((share, index) => {
                const checked = !excluded.has(share.username)
                return (
                  <TableRow key={share.username}>
                    <TableCell>
                      <Checkbox
                        checked={checked}
                        onCheckedChange={(value) =>
                          setChecked([share.username], value)
                        }
                        disabled={processing}
                        aria-label={share.username}
                      />
                    </TableCell>
                    <TableCell className='text-muted-foreground tabular-nums'>
                      {index + 1}
                    </TableCell>
                    <TableCell className='font-medium'>
                      {share.username}
                    </TableCell>
                    <TableCell className='text-right tabular-nums'>
                      {formatQuota(share.quota)}
                    </TableCell>
                    <TableCell className='text-right tabular-nums'>
                      {formatPercentOneDecimal(share.ratio * 100, locale)}
                    </TableCell>
                    <TableCell
                      className={cn(
                        'text-right font-medium tabular-nums',
                        !checked && 'text-muted-foreground line-through'
                      )}
                    >
                      {formatQuota(share.amount)}
                    </TableCell>
                  </TableRow>
                )
              })}
            </TableBody>
          </Table>
        )}

        <div className='text-muted-foreground flex flex-wrap gap-x-4 gap-y-1 text-xs'>
          <span>
            {t('To send')}:{' '}
            <span className='text-foreground font-medium tabular-nums'>
              {formatQuota(toSend)}
            </span>
          </span>
          <span>
            {t('Unsent')}:{' '}
            <span className='text-foreground font-medium tabular-nums'>
              {formatQuota(unsent)}
            </span>
          </span>
        </div>
      </div>

      <ConfirmDialog
        open={confirmOpen}
        onOpenChange={(open) => !processing && setConfirmOpen(open)}
        title={t('Confirm payout')}
        desc={t('Send {{amount}} to {{count}} users. Unsent: {{unsent}}', {
          amount: formatQuota(toSend),
          count: selected.length,
          unsent: formatQuota(unsent),
        })}
        confirmText={
          processing ? (
            <>
              <Loader2 className='size-4 animate-spin' />
              {t('Processing...')}
            </>
          ) : (
            t('Send payout')
          )
        }
        isLoading={processing}
        disabled={selected.length === 0}
        handleConfirm={() => void handlePayout()}
      >
        <div className='max-h-72 overflow-y-auto rounded-md border'>
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead>{t('Username')}</TableHead>
                <TableHead className='text-right'>{t('Amount')}</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {selected.map((share) => (
                <TableRow key={share.username}>
                  <TableCell className='font-medium'>
                    {share.username}
                  </TableCell>
                  <TableCell className='text-right tabular-nums'>
                    {formatQuota(share.amount)}
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        </div>
      </ConfirmDialog>
    </div>
  )
}
