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
        if (warning.kind === 'close') {
            return `This call is less than ${gap} after step ${warning.earlier + 1}. It will not go out.`;
        }
        return 'No direct message before this call. Add a DM step first to give the recipient context.';
    });
}

export function applyCallWarnings(element, warnings) {
    const lines = warningLines(warnings);
    element.replaceChildren();
    if (lines.length === 0) {
        element.hidden = true;
        return;
    }
    element.hidden = false;
    for (const [index, line] of lines.entries()) {
        const warning = warnings[index];
        const row = document.createElement('div');
        row.className = warning.kind === 'close' ? 'call-reach-attention' : 'policy-call-warning';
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

export function reachSummary(total, unreachable) {
    if (!total) return '';
    if (!unreachable) return total === 1 ? 'L1 responder can receive calls' : `All ${total} on L1 can receive calls`;
    if (total === 1) return 'L1 responder can’t receive calls';
    return `${unreachable} of ${total} on L1 can’t receive calls`;
}

function reasonText(reason) {
    switch (reason) {
        case 'no_number': return 'No phone number added';
        case 'unverified': return 'Phone number not verified';
        case 'not_covered': return 'No provider covers this number';
        default: return 'Cannot receive calls';
    }
}

let tipId = 0;

function addDetails(note, summary, people, names) {
    const trigger = document.createElement('button');
    trigger.type = 'button';
    trigger.className = 'call-reach-trigger';
    trigger.textContent = summary;
    const tip = document.createElement('div');
    tip.className = 'call-reach-tip';
    tip.id = `call-reach-tip-${++tipId}`;
    tip.setAttribute('role', 'tooltip');
    tip.hidden = true;
    trigger.setAttribute('aria-describedby', tip.id);
    for (const person of people) {
        const row = document.createElement('div');
        const name = document.createElement('strong');
        name.textContent = names.get(person.user_id) || 'Unknown responder';
        row.append(name, document.createTextNode(reasonText(person.reason)));
        tip.append(row);
    }
    let closing;
    const show = () => { clearTimeout(closing); tip.hidden = false; };
    const hide = () => { clearTimeout(closing); tip.hidden = true; };
    // A short grace period lets the pointer cross the gap into a long list.
    for (const target of [trigger, tip]) {
        target.addEventListener('mouseenter', show);
        target.addEventListener('mouseleave', () => { closing = setTimeout(hide, 150); });
    }
    trigger.addEventListener('focus', show);
    trigger.addEventListener('click', show);
    trigger.addEventListener('blur', hide);
    trigger.addEventListener('keydown', e => {
        if (e.key === 'Escape' && !tip.hidden) {
            e.stopPropagation();
            hide();
        }
    });
    note.replaceChildren(trigger, tip);
}

// Each edit replaces the note. A late answer must never update a new target.
export async function fillCallReach(note, ids, ask, names = new Map(), direct = false) {
    note.hidden = !ids.length;
    note.classList.remove('call-reach-attention');
    note.textContent = ids.length ? 'Checking phone availability…' : '';
    if (!ids.length) return;
    try {
        const { people } = await ask(ids);
        if (!note.isConnected) return;
        if (!Array.isArray(people) || people.length !== ids.length ||
            people.some((person, index) => person?.user_id !== ids[index])) {
            throw new Error('Incomplete phone availability response');
        }
        const missed = people.filter(person => person.reason);
        note.classList.toggle('call-reach-attention', missed.length > 0);
        if (direct) {
            const name = names.get(ids[0]) || 'This user';
            note.textContent = missed.length
                ? `${name} — ${reasonText(missed[0].reason)}`
                : `${name} can receive calls`;
            return;
        }
        const summary = reachSummary(ids.length, missed.length);
        if (missed.length) addDetails(note, summary, missed, names);
        else note.textContent = summary;
    } catch {
        note.classList.add('call-reach-attention');
        note.textContent = 'Could not check phone availability.';
    }
}

export function scheduleCallNote(ids, ask, names) {
    const note = document.createElement('div');
    note.className = 'call-reach-note';
    fillCallReach(note, ids, ask, names);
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
    fillCallReach,
    scheduleCallNote,
};
