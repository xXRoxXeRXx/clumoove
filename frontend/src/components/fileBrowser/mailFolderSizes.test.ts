import { describe, expect, it } from 'vitest';
import { mailSelectionBytes } from './mailFolderSizes';

const folders = [
  { path: '/INBOX', role: 'inbox', size_bytes: 100 },
  { path: '/Work', size_bytes: 50 },
  { path: '/Work/Old', size_bytes: 30 },
  { path: '/[Gmail]/Sent', role: 'sent', size_bytes: 20 },
  { path: '/[Gmail]/Trash', role: 'trash', size_bytes: 500 },
  { path: '/[Gmail]/All Mail', role: 'all', size_bytes: 120 },
];

describe('mailSelectionBytes', () => {
  it('adds only the chosen folders if every folder is chosen on its own', () => {
    expect(mailSelectionBytes(folders, ['/INBOX', '/Work'], false)).toBe(150);
  });

  it('adds subfolders, but spam and trash only if they are chosen themselves', () => {
    expect(mailSelectionBytes(folders, ['/Work'], true)).toBe(80);
    expect(mailSelectionBytes(folders, ['/[Gmail]/Trash'], true)).toBe(500);
  });

  it('does not count messages twice that "All Mail" repeats', () => {
    expect(mailSelectionBytes(folders, ['/[Gmail]'], true)).toBe(120);
    expect(mailSelectionBytes(folders, ['/INBOX', '/Work', '/[Gmail]'], true)).toBe(200);
  });
});
