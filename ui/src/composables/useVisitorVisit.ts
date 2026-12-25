import { pb } from '@/utils/pb'
import { useConfirm } from '@/composables/useConfirm'
import { useToast } from '@/composables/useToast'
import { outlivesToday } from '@/utils/visitorPass'
import type { Cardholder, Credential } from '@/types/pocketbase'

/**
 * The two ends of a visit, shared by the list, the detail page and the mint screen so
 * they cannot do it differently.
 *
 * Checking in is an ordinary PATCH: `cardholders` writes are `enroll`-gated, and the
 * change log records them. Checking out is the same PATCH backwards when the pass is good
 * for another day. When it is not, checking out is the revoke route, which ends the pass
 * and clears the check-in together.
 */
export function useVisitorVisit() {
  const { confirm } = useConfirm()
  const toast = useToast()

  /** Checking in somebody already on site moves them: one person is in one place. */
  async function checkIn(cardholderId: string, locationId: string): Promise<boolean> {
    try {
      await pb.collection('cardholders').update(cardholderId, {
        checked_in_at: new Date().toISOString(),
        checked_in_location: locationId,
      })
      toast.success('Checked in')
      return true
    } catch (err: any) {
      toast.error(err?.response?.message || err?.message || 'Failed to check in')
      return false
    }
  }

  /**
   * They have left. A pass that ends today ends now, so nobody walks out holding a live
   * one by accident; a pass for more days keeps working, so a contractor is not reissued
   * every morning. The dialog says which of the two is about to happen.
   *
   * The pass is fetched here rather than taken from the caller: the list does not load
   * credentials under every filter, and "not loaded" must not read as "has no pass" and
   * cancel two weeks of access.
   */
  async function checkOut(c: Cardholder): Promise<boolean> {
    let kept: Credential | undefined
    try {
      const passes = await pb
        .collection('credentials')
        .getFullList<Credential>({ filter: `user = "${c.id}"`, sort: '-created' })
      kept = passes.find((p) => outlivesToday(p))
    } catch (err: any) {
      toast.error(err?.response?.message || err?.message || 'Failed to check out')
      return false
    }

    const until = kept?.valid_until ? ` until ${new Date(kept.valid_until).toLocaleString()}` : ''
    const ok = await confirm({
      title: 'Check out this visitor?',
      message: `Check out ${c.name || c.email}?`,
      details: kept
        ? `They come off the “Here now” list. Their pass keeps working${until}, so they can come back. If they won’t be, revoke it.`
        : 'They come off the “Here now” list, and any pass they hold stops opening doors immediately, including their QR code.',
      confirmText: 'Check out',
      variant: 'warning',
    })
    if (!ok) return false
    try {
      if (kept) {
        await pb.collection('cardholders').update(c.id, { checked_in_at: '', checked_in_location: '' })
      } else {
        await pb.send(`/api/badge/visitors/${c.id}/revoke`, { method: 'POST' })
      }
      toast.success(kept ? 'Checked out. Their pass still works.' : 'Checked out')
      return true
    } catch (err: any) {
      toast.error(err?.response?.message || err?.message || 'Failed to check out')
      return false
    }
  }

  /**
   * End the visit for good and keep the person, so a return visit refreshes the same
   * record. Somebody still checked in is checked out by the same act.
   */
  async function revokePass(c: Cardholder): Promise<boolean> {
    const ok = await confirm({
      title: 'Revoke this pass?',
      message: `End the visit for ${c.name || c.email}?`,
      details:
        'Their pass stops opening doors immediately, including their QR code. They keep their sign-in, and their badge will say the pass is no longer valid.' +
        (c.checked_in_at ? ' They are also checked out.' : ''),
      confirmText: 'Revoke pass',
      variant: 'warning',
    })
    if (!ok) return false
    try {
      await pb.send(`/api/badge/visitors/${c.id}/revoke`, { method: 'POST' })
      toast.success('Visitor pass revoked')
      return true
    } catch (err: any) {
      toast.error(err?.response?.message || err?.message || 'Failed to revoke the pass')
      return false
    }
  }

  return { checkIn, checkOut, revokePass }
}
