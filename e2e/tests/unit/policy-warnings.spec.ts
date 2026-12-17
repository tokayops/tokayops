import { test, expect } from '@playwright/test';

/**
 * Call-step warnings, and which people "N of M" counts.
 *
 * The page loads the same module the app imports. The math is what the
 * editor shows, and applying it does not disable a save button that sits
 * beside the notice.
 */

test.describe('policy call warnings', () => {
  test.beforeEach(async ({ page }) => {
    await page.route('**/__policy-warnings-harness', route =>
      route.fulfill({
        contentType: 'text/html',
        body: '<!doctype html><script type="module" src="/js/core/policy-warnings.js"></script>',
      }));
    await page.goto('/__policy-warnings-harness');
    await page.waitForFunction(() => window.PolicyWarnings);
  });

  test('600 then 600 is quiet, 600 then 0 warns, five minutes does not', async ({ page }) => {
    const result = await page.evaluate(() => {
      const W = window.PolicyWarnings;
      const kinds = (steps: unknown[]) => W.callWarnings(steps).map(w => w.kind);
      return {
        far: kinds([
          { provider: 'slack', target_kind: 'dm', target_type: 'user', target_id: 'u', delay_seconds: 0 },
          { provider: 'phone', target_kind: 'call', target_type: 'user', target_id: 'u', delay_seconds: 600 },
          { provider: 'phone', target_kind: 'call', target_type: 'user', target_id: 'u', delay_seconds: 600 },
        ]),
        together: kinds([
          { provider: 'slack', target_kind: 'dm', target_type: 'user', target_id: 'u', delay_seconds: 0 },
          { provider: 'phone', target_kind: 'call', target_type: 'user', target_id: 'u', delay_seconds: 600 },
          { provider: 'phone', target_kind: 'call', target_type: 'user', target_id: 'u', delay_seconds: 0 },
        ]),
        exact: kinds([
          { provider: 'slack', target_kind: 'dm', target_type: 'user', target_id: 'u', delay_seconds: 0 },
          { provider: 'phone', target_kind: 'call', target_type: 'user', target_id: 'u', delay_seconds: 0 },
          { provider: 'phone', target_kind: 'call', target_type: 'user', target_id: 'u', delay_seconds: 300 },
        ]),
        closer: kinds([
          { provider: 'slack', target_kind: 'dm', target_type: 'user', target_id: 'u', delay_seconds: 0 },
          { provider: 'phone', target_kind: 'call', target_type: 'user', target_id: 'u', delay_seconds: 0 },
          { provider: 'phone', target_kind: 'call', target_type: 'user', target_id: 'u', delay_seconds: 299 },
        ]),
      };
    });

    expect(result.far).toEqual([]);
    expect(result.together).toEqual(['close']);
    expect(result.exact).toEqual([]);
    expect(result.closer).toEqual(['close']);
  });

  test('a step between the calls is part of the wait', async ({ page }) => {
    const kinds = await page.evaluate(() => window.PolicyWarnings.callWarnings([
      { provider: 'phone', target_kind: 'call', target_type: 'user', target_id: 'u', delay_seconds: 100 },
      { provider: 'slack', target_kind: 'dm', target_type: 'user', target_id: 'u', delay_seconds: 600 },
      { provider: 'phone', target_kind: 'call', target_type: 'user', target_id: 'u', delay_seconds: 0 },
    ]).map(w => w.kind));

    // The call delays alone are 100 and 0, which would warn. The message
    // between them puts the second call ten minutes after the first, so
    // only the first call, which has no message before it, is mentioned.
    expect(kinds).toEqual(['no_dm']);
  });

  test('different targets are not one call', async ({ page }) => {
    const kinds = await page.evaluate(() => window.PolicyWarnings.callWarnings([
      { provider: 'slack', target_kind: 'dm', target_type: 'user', target_id: 'a', delay_seconds: 0 },
      { provider: 'phone', target_kind: 'call', target_type: 'user', target_id: 'a', delay_seconds: 0 },
      { provider: 'slack', target_kind: 'dm', target_type: 'user', target_id: 'b', delay_seconds: 0 },
      { provider: 'phone', target_kind: 'call', target_type: 'user', target_id: 'b', delay_seconds: 0 },
    ]).map(w => w.kind));

    expect(kinds).toEqual([]);
  });

  test('a call with no earlier direct message warns, and a later one does not count', async ({ page }) => {
    const result = await page.evaluate(() => {
      const W = window.PolicyWarnings;
      const kinds = (steps: unknown[]) => W.callWarnings(steps).map(w => w.kind);
      return {
        none: kinds([
          { provider: 'phone', target_kind: 'call', target_type: 'user', target_id: 'u', delay_seconds: 0 },
        ]),
        after: kinds([
          { provider: 'phone', target_kind: 'call', target_type: 'user', target_id: 'u', delay_seconds: 0 },
          { provider: 'slack', target_kind: 'dm', target_type: 'user', target_id: 'u', delay_seconds: 0 },
        ]),
        other: kinds([
          { provider: 'slack', target_kind: 'dm', target_type: 'user', target_id: 'someone-else', delay_seconds: 0 },
          { provider: 'phone', target_kind: 'call', target_type: 'user', target_id: 'u', delay_seconds: 0 },
        ]),
        otherProvider: kinds([
          { provider: 'telegram', target_kind: 'dm', target_type: 'user', target_id: 'u', delay_seconds: 0 },
          { provider: 'phone', target_kind: 'call', target_type: 'user', target_id: 'u', delay_seconds: 600 },
        ]),
        otherType: kinds([
          { provider: 'slack', target_kind: 'dm', target_type: 'user', target_id: 'sched-1', delay_seconds: 0 },
          { provider: 'phone', target_kind: 'call', target_type: 'schedule', target_id: 'sched-1', delay_seconds: 0 },
        ]),
      };
    });

    expect(result.none).toEqual(['no_dm']);
    expect(result.after).toEqual(['no_dm']);
    expect(result.other).toEqual(['no_dm']);
    expect(result.otherProvider).toEqual([]);
    expect(result.otherType).toEqual(['no_dm']);
  });

  test('the notice does not block saving', async ({ page }) => {
    const result = await page.evaluate(() => {
      const save = document.createElement('button');
      save.id = 'save-policy-btn';
      save.textContent = 'Save Policy';
      const box = document.createElement('div');
      document.body.append(box, save);
      const loud = [
        { provider: 'phone', target_kind: 'call', target_type: 'user', target_id: 'u', delay_seconds: 0 },
      ];
      const quiet = [
        { provider: 'slack', target_kind: 'dm', target_type: 'user', target_id: 'u', delay_seconds: 0 },
        { provider: 'phone', target_kind: 'call', target_type: 'user', target_id: 'u', delay_seconds: 600 },
        { provider: 'phone', target_kind: 'call', target_type: 'user', target_id: 'u', delay_seconds: 600 },
      ];
      window.PolicyWarnings.applyCallWarnings(box, loud);
      const warned = { disabled: save.disabled, text: box.textContent, hidden: box.hidden };
      window.PolicyWarnings.applyCallWarnings(box, quiet);
      return { warned, quietDisabled: save.disabled, quietHidden: box.hidden };
    });

    expect(result.warned.disabled).toBe(false);
    expect(result.warned.hidden).toBe(false);
    expect(result.warned.text).toContain('no direct message');
    expect(result.quietDisabled).toBe(false);
    expect(result.quietHidden).toBe(true);
  });

  test('the schedule counts everyone drawn on L1, not who is on duty now', async ({ page }) => {
    const ids = await page.evaluate(() => window.PolicyWarnings.l1PeopleDrawn([
      { layer: 'l1', user_ids: ['ada'] },
      { layer: 'l1', user_ids: ['bea'] },
      { layer: 'l2', user_ids: ['cy'] },
      { layer: 'l1', source: 'override', user_ids: ['dee'] },
      { layer: 'l1', user_ids: ['ada'] },
    ]));

    expect(ids).toEqual(['ada', 'bea', 'dee']);
  });

  test('a policy counts named people and the L1 roster, not the person on duty', async ({ page }) => {
    const ids = await page.evaluate(() => {
      const onDuty = 'ada';
      const roster = [onDuty, 'bea', 'cy'];
      return window.PolicyWarnings.policyCallPeople([
        { target_kind: 'dm', target_type: 'user', target_id: 'ada' },
        { target_kind: 'call', target_type: 'user', target_id: 'umi' },
        { target_kind: 'call', target_type: 'schedule', target_id: 'sched-1' },
        { target_kind: 'call', target_type: 'schedule', target_id: '' },
      ], roster);
    });

    expect(ids).toEqual(['umi', 'ada', 'bea', 'cy']);
  });

  test('a schedule asks about who will take a call only where a policy calls it', async ({ page }) => {
    const result = await page.evaluate(() => {
      const W = window.PolicyWarnings;
      const entries = [
        { layer: 'l1', user_ids: ['ada'] },
        { layer: 'l2', user_ids: ['cy'] },
      ];
      return {
        called: W.scheduleCallPeople({ entries, called_by_policy: true }),
        notCalled: W.scheduleCallPeople({ entries, called_by_policy: false }),
        // A server that does not say.
        silent: W.scheduleCallPeople({ entries }),
        nothing: W.scheduleCallPeople(undefined),
      };
    });

    expect(result.called).toEqual(['ada']);
    expect(result.notCalled).toEqual([]);
    expect(result.silent).toEqual([]);
    expect(result.nothing).toEqual([]);
  });

  test('a schedule count is a caption, marked only when somebody is missed', async ({ page }) => {
    const result = await page.evaluate(async () => {
      const W = window.PolicyWarnings;
      const settle = () => new Promise(resolve => setTimeout(resolve, 0));
      const state = (note: Element) => ({
        text: note.textContent,
        hidden: (note as HTMLElement).hidden,
        marked: note.classList.contains('call-reach-attention'),
        boxed: note.classList.contains('policy-builder-alert'),
      });
      const people = (reasons: string[]) => ({
        people: reasons.map((reason, i) => ({ user_id: `u${i}`, reason })),
      });

      const missed = W.scheduleCallNote(['ada', 'bea'], async () => people(['no_number', '']));
      const className = missed.className;
      const checking = state(missed);
      document.body.append(missed);
      await settle();

      const fine = W.scheduleCallNote(['ada', 'bea'], async () => people(['', '']));
      document.body.append(fine);
      await settle();

      const failed = W.scheduleCallNote(['ada'], async () => {
        throw new Error('offline');
      });
      document.body.append(failed);
      await settle();

      return { className, checking, missed: state(missed), fine: state(fine), failed: state(failed) };
    });

    expect(result.className).toBe('call-reach-note');
    expect(result.checking).toEqual({
      text: 'Checking who will take a call…', hidden: false, marked: false, boxed: false,
    });
    expect(result.missed).toEqual({
      text: '1 of 2 will not take a call.', hidden: false, marked: true, boxed: false,
    });
    expect(result.fine).toEqual({
      text: '0 of 2 will not take a call.', hidden: false, marked: false, boxed: false,
    });
    expect(result.failed).toEqual({
      text: 'Could not check who will take a call.', hidden: false, marked: true, boxed: false,
    });
  });

  test('the count line never shows a phone number', async ({ page }) => {
    const result = await page.evaluate(async () => {
      const line = document.createElement('div');
      document.body.append(line);
      await window.PolicyWarnings.fillCallReach(line, ['ada', 'bea'], async () => ({
        people: [
          { user_id: 'ada', reason: 'no_number', value: '+14155550100' },
          { user_id: 'bea', reason: '' },
        ],
      }));
      const shown = line.textContent;
      await window.PolicyWarnings.fillCallReach(line, ['ada'], async () => ({
        people: [],
      }));
      return { shown, refused: line.textContent, number: line.innerHTML.includes('+1415') };
    });

    expect(result.shown).toBe('1 of 2 will not take a call.');
    expect(result.number).toBe(false);
    expect(result.refused).toBe('Could not check who will take a call.');
  });
});

test.describe('policy editor notice', () => {
  test('the builder has a warning and a count, and saving stays available', async ({ page }) => {
    await page.route('**/__policy-editor-harness', route =>
      route.fulfill({
        contentType: 'text/html',
        body: '<!doctype html><script>'
          + 'window.Permissions = { isAdmin() { return true; }, can() { return true; }, canAccessConfigure() { return true; } };'
          + 'window.State = { providers: ['
          + '{ name: "slack", supported_target_kinds: ["dm", "channel"] },'
          + '{ name: "phone", supported_target_kinds: ["call"] }'
          + '] };'
          + 'window.escapeHtml = (s) => String(s ?? "");'
          + '</script><script src="/js/components.js"></script>'
          + '<script type="module" src="/js/core/policy-warnings.js"></script>',
      }));
    await page.goto('/__policy-editor-harness');
    await page.waitForFunction(() => window.Components && window.PolicyWarnings);

    const result = await page.evaluate(() => {
      const html = window.Components.policyBuilderModal(null, [{ id: 't', name: 'Team' }], []);
      document.body.innerHTML = html
        + '<button type="button" id="save-policy-btn">Create Policy</button>';
      const box = document.getElementById('policy-call-warnings');
      const reach = document.getElementById('policy-call-reach');
      const save = document.getElementById('save-policy-btn');
      window.PolicyWarnings.applyCallWarnings(box, [
        { provider: 'phone', target_kind: 'call', target_type: 'user', target_id: 'u', delay_seconds: 600 },
        { provider: 'phone', target_kind: 'call', target_type: 'user', target_id: 'u', delay_seconds: 0 },
      ]);
      return {
        hadBox: !!box,
        hadReach: !!reach,
        saveDisabled: save.disabled,
        warning: box.textContent,
      };
    });

    expect(result.hadBox).toBe(true);
    expect(result.hadReach).toBe(true);
    expect(result.saveDisabled).toBe(false);
    expect(result.warning).toContain('less than 5 minutes apart');
    expect(result.warning).toContain('will not go out');
  });
});
