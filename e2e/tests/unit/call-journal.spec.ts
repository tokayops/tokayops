import { test, expect } from '@playwright/test';

/**
 * What the delivery journal says about an external call, and the link an
 * alert's history keeps to the call that covered one.
 *
 * "revoke requested" is the provider having accepted the request.
 * "withdrawn" is only the effect's state. A call that happened after the
 * request is not called withdrawn. The covering id is read from the row's
 * metadata, not from the sentence.
 */

const MODULE = '/js/modules/deliveries.js';

const delivery = {
  id: 'd1', status: 'succeeded', provider: 'phone', target_kind: 'user', target_ref: 'U1',
  form: 'one_shot', family: 'notification', kind: 'escalation',
  generation_no: 0, attempts_in_generation: 1, desired_revision: 0,
  created_at: '2026-11-25T12:00:00Z', updated_at: '2026-11-25T12:05:00Z',
  not_before: '2026-11-25T12:00:00Z', next_attempt_at: '2026-11-25T12:00:00Z',
};

test.describe('call journal', () => {
  test.beforeEach(async ({ page }) => {
    await page.route('**/__call-journal-harness', route =>
      route.fulfill({
        contentType: 'text/html',
        body: '<!doctype html><title>harness</title><div id="root"></div>',
      }));
    await page.goto('/__call-journal-harness');
  });

  test('a request the call then completed is requested, not withdrawn', async ({ page }) => {
    const shown = await page.evaluate(async ({ module, delivery }: { module: string, delivery: object }) => {
      const mod = await import(module);
      const root = document.getElementById('root')!;
      const draw = (effect: Record<string, string>) => {
        root.innerHTML = mod.journalPanel({
          delivery, attempts: [], observations: [], events: [], effects: [effect],
        });
        const line = root.querySelector('.journal-effect .timeline-message');
        return line ? line.textContent : '';
      };
      const happened = {
        external_ref: 'CA1', state: 'happened',
        revoke_requested_at: '2026-11-25T12:04:00Z', updated_at: '2026-11-25T12:05:00Z',
      };
      const withdrawn = { external_ref: 'CA2', state: 'withdrawn', updated_at: '2026-11-25T12:05:00Z' };
      const both = {
        external_ref: 'CA3', state: 'withdrawn',
        revoke_requested_at: '2026-11-25T12:04:00Z', updated_at: '2026-11-25T12:05:00Z',
      };
      return {
        happened: draw(happened),
        happenedWords: mod.effectWords(happened),
        withdrawn: draw(withdrawn),
        withdrawnWords: mod.effectWords(withdrawn),
        both: draw(both),
      };
    }, { module: MODULE, delivery });

    expect(shown.happened).toBe('Call CA1, happened, revoke requested');
    expect(shown.happened).toBe(shown.happenedWords);
    expect(shown.happened).not.toContain('withdrawn');
    expect(shown.withdrawn).toBe('Call CA2, withdrawn');
    expect(shown.withdrawn).toBe(shown.withdrawnWords);
    expect(shown.withdrawn).not.toContain('revoke requested');
    expect(shown.both).toBe('Call CA3, withdrawn, revoke requested');
  });
});

test.describe('covered call on the alert history', () => {
  test.beforeEach(async ({ page }) => {
    await page.route('**/__covered-call-harness', route =>
      route.fulfill({
        contentType: 'text/html',
        body: '<!doctype html><title>harness</title><script src="/js/components.js"></script><div id="root"></div>',
      }));
    await page.goto('/__covered-call-harness');
  });

  test('the covering delivery is the id on the row', async ({ page }) => {
    const sentence = 'Not called again: this person was called within the last few minutes';
    const result = await page.evaluate((message: string) => {
      const draw = (admin: boolean) => {
        (window as any).Permissions = { isAdmin: () => admin };
        const root = document.getElementById('root')!;
        root.innerHTML = (window as any).Components.timelineEvent({
          type: 'notification_sent',
          message,
          created_at: '2026-11-25T12:05:00Z',
          actor: 'system',
          metadata: {
            intent_id: 'asker',
            provider: 'phone',
            target_kind: 'user',
            target_ref: 'U1',
            covered_by_intent_id: 'owner-call',
          },
        });
        const covered = root.querySelector('[data-covered-by]');
        return {
          message: root.querySelector('.timeline-message')!.textContent,
          coveredId: covered ? (covered as HTMLElement).dataset.deliveryId : '',
          coveredText: covered ? covered.textContent : '',
        };
      };
      return { admin: draw(true), member: draw(false) };
    }, sentence);

    expect(result.admin.message).toBe(sentence);
    expect(result.admin.coveredId).toBe('owner-call');
    expect(result.admin.coveredText).toBe('covered by');
    expect(result.member.message).toBe(sentence);
    expect(result.member.coveredId).toBe('');
  });
});
