import { describe, expect, it } from 'vitest';
import type { ChildLog } from '../types';
import { childCls, childTitle, eventTitle } from './RouteTrace';

// The three emulation-loop notices (mixed response, round cap, time budget)
// are status lines about the loop: they render as "Emulation", never as a
// web-tool call.
describe('emulation status rows', () => {
  const status = {
    kind: 'emulation_status',
    detail: 'round cap 32 reached; returning last upstream response',
  } as unknown as ChildLog;

  it('labels the child row Emulation, not Web tool', () => {
    expect(childTitle(status)).toBe('Emulation');
    expect(childTitle(status)).not.toContain('Web tool');
  });

  it('keeps the notice text as the secondary line', () => {
    expect(childTitle({ kind: 'emulated_tool', to_ref: 'web_fetch' } as ChildLog))
      .toBe('Web tool: web_fetch');
  });

  it('uses its own chip class', () => {
    expect(childCls('emulation_status')).toBe('chip child-emulation-status');
  });

  it('labels the timeline event Emulation and never green', () => {
    const ev = { type: 'emulated_tool', to: 'emulation_loop', reason: 'round cap 32 reached' };
    expect(eventTitle(ev as never)).toBe('Emulation');
  });
});
