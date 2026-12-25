import type { Cardholder, Credential } from '@/types/pocketbase'
import type { SoftTone } from '@/utils/badges'

/**
 * One visit's pass, reduced to the single state an operator reads.
 *
 * # Why the credential and not the person
 *
 * Validity lives on the CREDENTIAL, which is what the edge enforces: `policy.Decide` reads
 * `valid_from`/`valid_until` at the door, offline included. Anything the console derived
 * from somewhere else — the cardholder row, the badge login, a mint timestamp — could
 * disagree with the doors, and the doors would win.
 *
 * # Why it is shared
 *
 * The cardholder list (in its Visitors filter) and the cardholder detail page both answer
 * "is this pass working". They were separate derivations on two separate pages, which is how
 * the same visit ends up described two ways — the kind of discrepancy that teaches an
 * operator to stop trusting the console. One function, one answer. It lives in `utils`
 * rather than beside a view because both callers are now cardholder views and neither owns
 * it.
 *
 * # Ordering
 *
 * A suspended CARDHOLDER outranks every credential: `policy.Decide` denies them at a reader
 * regardless, so showing a live pass would contradict the door. After that the newest
 * credential decides, matching what the badge tier's own `evaluatePass` does — a visitor who
 * was reissued a pass is described by the pass they now hold, not the one they used to.
 */
export interface VisitorPass {
  label: string
  tone: SoftTone
  /** The credential the label describes, or null when there is none. */
  credential: Credential | null
}

/**
 * `credentials` may be in any order; the newest is found here rather than assumed, so a
 * caller cannot get a different answer by sorting differently.
 */
export function visitorPassState(
  cardholder: Cardholder | null,
  credentials: Credential[],
): VisitorPass {
  if (cardholder?.status === 'suspended') {
    return { label: 'suspended', tone: 'warning', credential: null }
  }
  if (!credentials.length) {
    return { label: 'no pass', tone: 'neutral', credential: null }
  }

  const newest = [...credentials].sort(
    (a, b) => new Date(b.created || 0).getTime() - new Date(a.created || 0).getTime(),
  )[0]

  if (newest.status === 'revoked') return { label: 'revoked', tone: 'neutral', credential: newest }
  if (newest.status === 'suspended') return { label: 'suspended', tone: 'warning', credential: newest }

  const now = Date.now()
  const until = newest.valid_until ? new Date(newest.valid_until).getTime() : 0
  const from = newest.valid_from ? new Date(newest.valid_from).getTime() : 0
  // An unparseable bound reads as UNBOUNDED rather than as expired: the same fail-direction
  // the edge takes, so the console never claims a pass is dead that the doors will honour.
  if (until && !isNaN(until) && until < now) {
    return { label: 'expired', tone: 'warning', credential: newest }
  }
  if (from && !isNaN(from) && from > now) {
    return { label: 'not yet valid', tone: 'neutral', credential: newest }
  }
  return { label: 'active', tone: 'success', credential: newest }
}

/**
 * Still on site after the pass ran out. Asked of the DATE rather than of the `expired`
 * label, because the hourly sweep (internal/badgesweep) marks a lapsed pass revoked, and
 * somebody who has overstayed must not stop looking overdue an hour later.
 */
export function isOverdue(cardholder: Cardholder | null, pass: VisitorPass): boolean {
  const until = pass.credential?.valid_until
  return !!cardholder?.checked_in_at && !!until && new Date(until).getTime() < Date.now()
}

/**
 * Is this pass good for another day? It is what decides whether checking out keeps it.
 * "Today" is the browser's, like the date the operator typed when issuing it. No expiry
 * means unbounded, as it does at the door.
 */
export function outlivesToday(credential: Credential | null): boolean {
  if (credential?.status !== 'active') return false
  if (!credential.valid_until) return true
  const midnight = new Date()
  midnight.setHours(24, 0, 0, 0)
  return new Date(credential.valid_until).getTime() > midnight.getTime()
}

/** The state values the Visitors filter offers as chips, in the order they are shown. */
export const VISITOR_STATES = ['active', 'not yet valid', 'expired', 'revoked', 'no pass'] as const
export type VisitorStateFilter = (typeof VISITOR_STATES)[number]
