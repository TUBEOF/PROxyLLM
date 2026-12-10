import { describe, expect, it } from 'vitest';
import { formatCountdown, relativeAge } from './time';

// The limit readouts: a session window reads in hours, a weekly one in days,
// and a past instant reads as an age. Boundaries are pinned because an
// off-by-one here is a wrong number an operator acts on.
describe('formatCountdown', () => {
  const cases: Array<[number, string]> = [
    [0, '<1m'],
    [59, '<1m'],
    [60, '1m'],
    [3599, '59m'],
    [3600, '1h'],
    [3660, '1h 1m'],
    [86400, '1d'],
    [90000, '1d 1h'],
    [172800, '2d'],
  ];
  for (const [secs, want] of cases) {
    it(`${secs} seconds renders ${want}`, () => {
      expect(formatCountdown(secs)).toBe(want);
    });
  }
});

describe('relativeAge', () => {
  const now = 1_760_000_000_000; // fixed clock, milliseconds
  const cases: Array<[number, string]> = [
    [now - 30_000, 'just now'],
    [now - 60_000, '1m ago'],
    [now - 3_600_000, '1h ago'],
    [now - 86_400_000, '1d ago'],
    [now + 100_000, 'just now'], // a future instant never reads negative
  ];
  for (const [unixMs, want] of cases) {
    it(`${unixMs} renders ${want}`, () => {
      expect(relativeAge(unixMs / 1000, now)).toBe(want);
    });
  }
});
