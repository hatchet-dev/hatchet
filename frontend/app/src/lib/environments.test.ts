import {
  isEnvironmentColor,
  normalizeShortName,
  suggestShortName,
} from './environments';
import assert from 'node:assert/strict';
import { test } from 'node:test';

test('only #rrggbb colors are accepted', () => {
  assert.equal(isEnvironmentColor('#16a34a'), true);
  assert.equal(isEnvironmentColor('#16A34A'), true);
  for (const value of [
    '#abc',
    '16a34a',
    'red',
    '#16a34a; background: url(/x)',
    'url(/track)',
    'rgb(0,0,0)',
    '#16a34a\n',
  ]) {
    assert.equal(isEnvironmentColor(value), false, value);
  }
});

test('short names are uppercased, stripped of spaces and capped at 4', () => {
  assert.equal(normalizeShortName('prod'), 'PROD');
  assert.equal(normalizeShortName('pre prod'), 'PREP');
  assert.equal(normalizeShortName(' qa '), 'QA');
});

test('short name suggestions', () => {
  assert.equal(suggestShortName('Development'), 'DEV');
  assert.equal(suggestShortName('production'), 'PROD');
  assert.equal(suggestShortName('Preprod'), 'PREP');
  assert.equal(suggestShortName('load test eu'), 'LTE');
  assert.equal(suggestShortName(''), '');
});
