// Ask AI in a flow that runs by itself (an event, a schedule, a webhook) is the
// app's own work: Pocket AI runs it only on the person's Anthropic API key. This
// asks once every few minutes whether that key is missing, so the editor can say so.
import { useEffect, useState } from 'react'
import { api, V1 } from './api'
import type { Flow } from './types'

export interface AIKey { needs_key: boolean; setup_url?: string }

export const KEY_NOTE = 'This flow runs by itself, so its AI step needs an API key (Anthropic, OpenAI or Google) in Pocket AI.'
const KEY_TOAST = 'This flow runs by itself, so its AI step needs an AI API key in Pocket AI.'

const TTL = 3 * 60_000
let cached: { at: number; v: Promise<AIKey> } | null = null

export function loadAIKey(): Promise<AIKey> {
  if (!cached || Date.now() - cached.at > TTL) {
    const v = api.get<AIKey>(`${V1}/ai/key`).catch(() => ({ needs_key: false }))
    cached = { at: Date.now(), v }
  }
  return cached.v
}

export function useAIKey(on = true): AIKey | null {
  const [k, setK] = useState<AIKey | null>(null)
  useEffect(() => { if (on) loadAIKey().then(setK) }, [on])
  return k
}

/** The flow starts by itself and has an Ask AI step that is switched on. */
export function runsAIByItself(f: Pick<Flow, 'trigger_kind' | 'steps'>): boolean {
  return f.trigger_kind !== 'manual' && f.steps.some(s => s.kind === 'ai' && !s.off)
}

/** After saving or switching a flow on: the note as a toast with the setup link, when a key is missing. Never blocks. */
export async function keyNoteAfterSave(f: Pick<Flow, 'enabled' | 'trigger_kind' | 'steps'>, toast: (msg: string, kind?: 'ok' | 'err', action?: { label: string; run: () => void }) => void, saved: string) {
  if (!f.enabled || !runsAIByItself(f)) { if (saved) toast(saved); return }
  const k = await loadAIKey()
  if (!k.needs_key) { if (saved) toast(saved); return }
  toast(`${saved ? saved + '. ' : ''}${KEY_TOAST}`, 'ok', k.setup_url ? { label: 'Set it up →', run: () => window.open(k.setup_url, '_blank', 'noopener') } : undefined)
}
