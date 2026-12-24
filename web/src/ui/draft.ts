// One client ID per draft. Sending the same draft again after a failed send
// reuses its ID, and the store posts a message once per ID.
export interface DraftId { key: string; id: string }

export function draftId(previous: DraftId | undefined, draft: unknown): DraftId {
  const key = JSON.stringify(draft);
  return previous?.key === key ? previous : { key, id: crypto.randomUUID() };
}
