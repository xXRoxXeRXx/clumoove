import { describe, expect, it } from 'vitest';
import { newPassphraseProblem } from './passphrase';

const problem = (passphrase: string, confirmation = passphrase) => newPassphraseProblem({ passphrase, confirmation });

describe('newPassphraseProblem', () => {
  it('counts characters like the backend', () => {
    expect(problem('elevenchars')).toBe('tooShort');
    expect(problem('twelve chars')).toBeNull();
    expect(problem('ü'.repeat(11))).toBe('tooShort');
    expect(problem('ü'.repeat(12))).toBeNull();
    expect(problem('u\u0308'.repeat(6))).toBe('tooShort');
    expect(problem('🔑'.repeat(6))).toBe('tooShort');
    expect(problem('')).toBe('tooShort');
  });

  it('requires the same entry twice', () => {
    expect(problem('correct horse battery', 'correct horse batter')).toBe('mismatch');
    expect(problem('correct horse battery', '')).toBe('mismatch');
  });
});
