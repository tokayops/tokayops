/**
 * What the policy editor says before a call is saved, and which people a
 * schedule or a policy is asking about.
 *
 * A step fires at the sum of every delay before it, including steps that are
 * not calls. That is the moment the engine admits it at
 * (internal/engine/plan.go). The gap between two delay fields is a different
 * number, and warning from it would stay quiet when two calls land together
 * and speak when a message between them has already pushed them apart.
 *
 * The window is outbound.PhoneSlotWindow. Exactly that far apart is allowed.
 * Closer means strictly less: the later call is the one the slot turns into
 * a coalesced delivery.
 *
 * "N of M" is the people a call can land on across the range in front of
 * you, not the person on duty this minute. On a calendar that is every L1
 * person drawn in the open range, overrides included and L2 left out, because
 * a call into a schedule rings L1. On a policy it is the people a call step
 * names, plus the team's L1 membership when a call step targets the schedule.
 * The browser asks the server about those ids. It never sees a number.
 *
 * A schedule is asked about only where a Phone Call step targets it. The
 * render and the preview say so (called_by_policy): for a schedule no policy
 * calls, who would take a call is a question about nothing.
 */

/** Same length as outbound.PhoneSlotWindow. */
export const CALL_SLOT_WINDOW_SECONDS = 5 * 60;

function delaySeconds(step) {
    const n = Number(step?.delay_seconds);
    if (!Number.isFinite(n) || n <= 0) return 0;
    return Math.floor(n);
}

function sameTarget(a, b) {
    return !!a?.target_id && a.target_type === b?.target_type && a.target_id === b.target_id;
}

function offsetsOf(steps) {
    let at = 0;
    return steps.map((step) => {
        at += delaySeconds(step);
        return at;
    });
}

/**
 * Warnings for one policy, in step order. A step with no target is still
 * being filled in, and is not warned about.
 *
 * @param {Array} steps
 * @param {number} [windowSeconds]
 * @returns {Array<{kind: 'close'|'no_dm', step: number, earlier?: number}>}
 */
export function callWarnings(steps, windowSeconds = CALL_SLOT_WINDOW_SECONDS) {
    const list = Array.isArray(steps) ? steps : [];
    const offsets = offsetsOf(list);
    const warnings = [];
    for (let i = 0; i < list.length; i++) {
        const step = list[i];
        if (step?.target_kind !== 'call' || !step.target_id) continue;

        // Offsets only grow, so the nearest earlier call to this target is
        // the only one that can sit inside the window. An older one is
        // further away.
        for (let j = i - 1; j >= 0; j--) {
            if (list[j]?.target_kind !== 'call' || !sameTarget(step, list[j])) continue;
            if (offsets[i] - offsets[j] < windowSeconds) {
                warnings.push({ kind: 'close', step: i, earlier: j });
            }
            break;
        }

        let told = false;
        for (let j = 0; j < i; j++) {
            if (list[j]?.target_kind === 'dm' && sameTarget(step, list[j])) {
                told = true;
                break;
            }
        }
        if (!told) warnings.push({ kind: 'no_dm', step: i });
    }
    return warnings;
}

function apart(windowSeconds) {
    if (windowSeconds % 60 === 0) return `${windowSeconds / 60} minutes`;
    return `${windowSeconds} seconds`;
}

/** The sentences the editor shows. One warning, one sentence. */
export function warningLines(warnings, windowSeconds = CALL_SLOT_WINDOW_SECONDS) {
    const gap = apart(windowSeconds);
    return (warnings || []).map((warning) => {
        const step = warning.step + 1;
        if (warning.kind === 'close') {
            const earlier = warning.earlier + 1;
            return `Step ${step} and step ${earlier} call the same target less than ${gap} apart. The later call will not go out.`;
        }
        return `Step ${step} calls this target with no direct message to them first.`;
    });
}

/**
 * Write the warnings into element. Saving is not this function's decision:
 * it does not disable anything.
 *
 * @param {HTMLElement} element
 * @param {Array} steps
 * @param {number} [windowSeconds]
 */
export function applyCallWarnings(element, steps, windowSeconds = CALL_SLOT_WINDOW_SECONDS) {
    if (!element) return;
    const lines = warningLines(callWarnings(steps, windowSeconds), windowSeconds);
    element.replaceChildren();
    if (lines.length === 0) {
        element.hidden = true;
        return;
    }
    element.hidden = false;
    for (const line of lines) {
        const row = document.createElement('div');
        row.className = 'policy-call-warning';
        row.textContent = line;
        element.appendChild(row);
    }
}

/**
 * L1 people drawn in a schedule range, in the order they first appear.
 * The person on duty this minute is not selected out. L2 is not called.
 *
 * @param {Array} entries - schedule render entries
 * @returns {string[]}
 */
export function l1PeopleDrawn(entries) {
    const ids = [];
    const seen = new Set();
    for (const entry of entries || []) {
        if (entry?.layer !== 'l1') continue;
        for (const id of entry.user_ids || []) {
            if (!id || seen.has(id)) continue;
            seen.add(id);
            ids.push(id);
        }
    }
    return ids;
}

/**
 * L1 people a schedule view asks about, and none where no policy calls the
 * schedule.
 *
 * @param {Object} render - a schedule render or a preview response
 * @returns {string[]}
 */
export function scheduleCallPeople(render) {
    if (!render?.called_by_policy) return [];
    return l1PeopleDrawn(render?.entries);
}

/**
 * People a policy's call steps can ring.
 * A schedule step contributes the team's L1 membership, not whoever is on
 * duty now. A call step that names a person contributes that person.
 *
 * @param {Array} steps
 * @param {string[]} l1UserIds
 * @returns {string[]}
 */
export function policyCallPeople(steps, l1UserIds) {
    const ids = [];
    const seen = new Set();
    const add = (id) => {
        if (!id || seen.has(id)) return;
        seen.add(id);
        ids.push(id);
    };
    let targetsSchedule = false;
    for (const step of steps || []) {
        if (step?.target_kind !== 'call') continue;
        if (step.target_type === 'user') add(step.target_id);
        if (step.target_type === 'schedule' && step.target_id) targetsSchedule = true;
    }
    if (targetsSchedule) {
        for (const id of l1UserIds || []) add(id);
    }
    return ids;
}

/** "2 of 5 will not take a call." Empty when there is nobody to count. */
export function reachSummary(total, unreachable) {
    if (!total) return '';
    return `${unreachable} of ${total} will not take a call.`;
}

/**
 * How many of the asked people will not take a call.
 * A short or long answer is not zero: it is not an answer.
 *
 * @param {Array} people
 * @param {number} expected
 * @returns {number|null}
 */
export function unreachableCount(people, expected) {
    if (!Array.isArray(people) || people.length !== expected) return null;
    let n = 0;
    for (const person of people) {
        if (person?.reason) n += 1;
    }
    return n;
}

const reachTokens = new WeakMap();

/**
 * Ask who among ids will not take a call, and write only the count.
 * A newer ask for the same element wins. The response is not copied onto
 * the page: a number that arrived anyway stays off the screen.
 *
 * @param {HTMLElement} element
 * @param {string[]} ids
 * @param {(ids: string[]) => Promise<{people?: Array}>} ask
 * @param {string} [alertClass] - marks a count to notice, or a failed check
 */
export async function fillCallReach(element, ids, ask, alertClass = 'policy-builder-alert') {
    if (!element) return;
    const token = {};
    reachTokens.set(element, token);
    const still = () => reachTokens.get(element) === token && element.isConnected;

    if (!ids?.length) {
        element.textContent = '';
        element.hidden = true;
        element.classList.remove(alertClass);
        return;
    }

    element.hidden = false;
    element.classList.remove(alertClass);
    element.textContent = 'Checking who will take a call…';
    try {
        const res = await ask(ids);
        if (!still()) return;
        const n = unreachableCount(res?.people, ids.length);
        if (n === null) {
            element.classList.add(alertClass);
            element.textContent = 'Could not check who will take a call.';
            return;
        }
        element.classList.toggle(alertClass, n > 0);
        element.textContent = reachSummary(ids.length, n);
    } catch {
        if (!still()) return;
        element.classList.add(alertClass);
        element.textContent = 'Could not check who will take a call.';
    }
}

/**
 * The caption a schedule view writes the count into. A line of text, and
 * marked only when somebody will be missed or the check failed. The caller
 * places it; the count shows it.
 *
 * @param {string[]} ids
 * @param {(ids: string[]) => Promise<{people?: Array}>} ask
 * @returns {HTMLElement}
 */
export function scheduleCallNote(ids, ask) {
    const note = document.createElement('div');
    note.className = 'call-reach-note';
    note.hidden = true;
    fillCallReach(note, ids, ask, 'call-reach-attention');
    return note;
}

window.PolicyWarnings = {
    CALL_SLOT_WINDOW_SECONDS,
    callWarnings,
    warningLines,
    applyCallWarnings,
    l1PeopleDrawn,
    scheduleCallPeople,
    policyCallPeople,
    reachSummary,
    unreachableCount,
    fillCallReach,
    scheduleCallNote,
};
