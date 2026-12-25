/**
 * A choice kept per browser: a desk sits in one building, so the location it picked
 * last is the one it will want next. Storage can be blocked, and losing the shortcut
 * must never break the page, so both sides swallow the error.
 */
export function recall(key: string): string {
  try {
    return localStorage.getItem(key) || ''
  } catch {
    return ''
  }
}

export function remember(key: string, value: string): void {
  try {
    localStorage.setItem(key, value)
  } catch {
    /* the choice still holds for this page */
  }
}
