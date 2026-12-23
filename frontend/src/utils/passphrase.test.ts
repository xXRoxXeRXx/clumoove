import { afterEach, describe, expect, it, vi } from 'vitest';
import { generatePassphrase, newPassphraseProblem } from './passphrase';

const problem = (passphrase: string, confirmation = passphrase) => newPassphraseProblem({ passphrase, confirmation });

describe('newPassphraseProblem', () => {
  it('counts characters like the backend', () => {
    expect(problem('elevenchars')).toBe('tooShort');
    expect(problem('twelve chars')).toBeNull();
    expect(problem('ü'.repeat(11))).toBe('tooShort');
    expect(problem('üöäßéè'.repeat(2) + 'x')).toBeNull();
    expect(problem('u\u0308'.repeat(6))).toBe('tooShort');
    expect(problem('🔑'.repeat(6))).toBe('tooShort');
    expect(problem('')).toBe('tooShort');
  });

  it('refuses what is guessed first, like the backend', () => {
    for (const simple of ['aaaaaaaaaaaa', 'ababababcdcd', '123456789012', 'passwordpassword', 'passwort passwort ', 'ü'.repeat(12)]) {
      expect(problem(simple)).toBe('tooSimple');
    }
    for (const accepted of ['twelve chars', 'correct horse battery staple', 'k7m2q-x9w4r']) {
      expect(problem(accepted + '!')).toBeNull();
    }
  });

  it('requires the same entry twice', () => {
    expect(problem('correct horse battery', 'correct horse batter')).toBe('mismatch');
    expect(problem('correct horse battery', '')).toBe('mismatch');
  });
});

describe('generatePassphrase', () => {
  afterEach(() => vi.restoreAllMocks());

  it('produces passphrases that are accepted and never repeat', () => {
    const generated = Array.from({ length: 200 }, generatePassphrase);
    expect(new Set(generated).size).toBe(200);
    for (const passphrase of generated) {
      expect(passphrase).toMatch(/^[a-z2-9]{5}(-[a-z2-9]{5}){4}$/);
      expect(problem(passphrase)).toBeNull();
    }
  });

  it('uses each of 32 characters equally often, which gives 125 bits', () => {
    let next = 0;
    vi.spyOn(crypto, 'getRandomValues').mockImplementation((array) => {
      const bytes = array as unknown as Uint8Array;
      for (let i = 0; i < bytes.length; i += 1) bytes[i] = next++;
      return array;
    });
    // 256 passphrases of 25 characters consume every byte value 25 times.
    const counts = new Map<string, number>();
    for (const character of Array.from({ length: 256 }, generatePassphrase).join('').replaceAll('-', '')) {
      counts.set(character, (counts.get(character) ?? 0) + 1);
    }
    expect(counts.size).toBe(32);
    expect(new Set(counts.values())).toEqual(new Set([200]));
  });
});
