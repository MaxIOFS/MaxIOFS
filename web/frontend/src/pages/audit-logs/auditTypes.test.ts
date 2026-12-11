import { describe, expect, it } from 'vitest';
import { readFileSync, readdirSync } from 'fs';
import { join } from 'path';
import { EVENT_TYPES, RESOURCE_TYPES, localeKey } from './auditTypes';

const localesDir = join(__dirname, '../../locales');
const languages = readdirSync(localesDir);
const labels = (language: string): Record<string, string> =>
  JSON.parse(readFileSync(join(localesDir, language, 'auditLogs.json'), 'utf-8'));

// Every type the filters list has its label in every language of the console.
describe('audit log types', () => {
  it('are each listed once', () => {
    expect(new Set(EVENT_TYPES).size).toBe(EVENT_TYPES.length);
    expect(new Set(RESOURCE_TYPES).size).toBe(RESOURCE_TYPES.length);
  });

  it.each(languages)('have a label in %s', (language) => {
    const translated = labels(language);
    const missing = [...EVENT_TYPES, ...RESOURCE_TYPES].map(localeKey).filter((key) => !translated[key]);
    expect(missing).toEqual([]);
  });

  it('name their translation key in camel case', () => {
    expect(localeKey('access_key_created')).toBe('accessKeyCreated');
    expect(localeKey('2fa_enabled')).toBe('2faEnabled');
    expect(localeKey('user')).toBe('user');
    expect(localeKey('replication.rule.created')).toBe('replicationRuleCreated');
  });
});
