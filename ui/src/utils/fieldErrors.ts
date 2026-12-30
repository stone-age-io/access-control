/**
 * What the server refused, by field: `{ code: 'Another person already has…' }`. Empty
 * when the failure was not about a field, such as a lost connection.
 */
export function fieldErrors(err: any): Record<string, string> {
  const refused: Record<string, { message?: string }> = err?.response?.data ?? {}
  return Object.fromEntries(Object.entries(refused).map(([field, v]) => [field, v?.message ?? '']))
}
