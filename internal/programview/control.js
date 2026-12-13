"use strict";

// Program control console. It reads the channel and sends commands through
// the Program control JSON routes. A command keeps its command ID and its
// exact request bytes in the memory of this page until an answer proves
// its outcome, so the operator can repeat it safely. A reload forgets
// every pending command.

// The DOM keeps the item kind names of the removed Protocol Buffer
// contract as fixed strings. The browser certification compares them with
// Display evidence. The JSON routes use the domain names.
const DOM_ITEM_KINDS = {
  Standby: "PROGRAM_ITEM_KIND_STANDBY",
  Upcoming: "PROGRAM_ITEM_KIND_UPCOMING",
  Starting: "PROGRAM_ITEM_KIND_STARTING",
  Entry: "PROGRAM_ITEM_KIND_ENTRY",
  Ending: "PROGRAM_ITEM_KIND_ENDING",
  Result: "PROGRAM_ITEM_KIND_RESULT",
};
const CONTROL_ACTIONS = {
  CONTROL_ACTION_CLAIM: "Claim",
  CONTROL_ACTION_REQUEST_HANDOVER: "RequestHandover",
  CONTROL_ACTION_HANDOVER: "Handover",
  CONTROL_ACTION_TAKEOVER: "Takeover",
  CONTROL_ACTION_DISCONNECT: "Disconnect",
};
const CONTROL_LABELS = {
  Claim: "Claim",
  RequestHandover: "Request handover",
  Handover: "Hand over",
  Takeover: "Confirmed takeover",
  Disconnect: "Mark me disconnected",
};
// RESULT_ACTIONS names the item that each Result action acts on and the
// statuses that offer it. The service decides; the page hides only what
// cannot apply now.
const RESULT_ACTIONS = {
  Reveal: {label: "Reveal", onStage: true, statuses: ["Taken"]},
  ReplayReveal: {label: "Replay reveal", onStage: true, statuses: ["Revealed"]},
  SkipToFinal: {label: "Skip to final", onStage: true, statuses: ["Taken", "Revealing"]},
  SkipFromStage: {label: "Skip from stage", onStage: false, statuses: ["Pending"]},
};

// Codes of steps that are pure functions of the request bytes, its headers
// and the server build. Such an attempt did not run.
const ATTEMPT_REFUSED_CODES = new Set([
  "invalid_argument",
  "permission_denied",
  "method_not_allowed",
  "resource_exhausted",
  "reload_required",
]);
// Codes of a channel read refusal that can mean another signed-in Account.
const ACCOUNT_REFUSAL_CODES = new Set(["unauthenticated", "permission_denied", "not_found"]);
const ATTEMPT_TIMEOUT_MS = 15000;
const BACKOFF_BASE_MS = 1000;
const READ_RETRY_MAX_MS = 10000;
const STREAM_RETRY_MAX_MS = 30000;
const REVEALING_READ_MS = 1000;
const EVENT_SOURCE_CLOSED = 2;
const RELOAD_KEY = "beamers-program-reload";
const UNKNOWN_OUTCOME = "outcome unknown: check Program Output";

// classifyAnswer decides what one attempt proves. answer is {thrown: true}
// or {status, body}, where body is the parsed JSON or null.
function classifyAnswer(answer) {
  if (answer.thrown) return {kind: "uncertain"};
  if (answer.status === 204) return {kind: "resolved"};
  const body = answer.body;
  const form = body !== null && typeof body === "object" && !Array.isArray(body) &&
    typeof body.code === "string" && typeof body.message === "string";
  if (!form || answer.status < 400) return {kind: "uncertain"};
  const outcome = {code: body.code, message: body.message};
  if (body.recorded === true) {
    return {
      ...outcome, kind: "resolved",
      replayed: body.replayed === true,
      generationChanged: body.generation_changed === true,
    };
  }
  // The handler refused the command before the service ran; nothing of
  // the command happened.
  if (body.code === "account_mismatch") return {...outcome, kind: "account"};
  if (ATTEMPT_REFUSED_CODES.has(body.code)) return {...outcome, kind: "refused"};
  return {...outcome, kind: "uncertain"};
}

// refKey is a canonical string for a complete item reference, so two items
// compare equal only when every identity member is equal.
function refKey(ref) {
  if (!ref) return "";
  const result = ref.result
    ? [ref.result.kind, ref.result.competition_session_id ?? 0,
      ref.result.award_key ?? "", ref.result.display_order]
    : null;
  return JSON.stringify([ref.kind, ref.entry_id ?? 0, ref.retry === true, result]);
}

function sameRef(left, right) {
  return Boolean(left) && Boolean(right) && refKey(left) === refKey(right);
}

// resultTarget returns the Result that an action names: Program Output, or
// for Skip from stage the Preview when it is also Next.
function resultTarget(channel, action) {
  const spec = RESULT_ACTIONS[action];
  if (!spec) return null;
  const item = spec.onStage
    ? channel.program_output
    : channel.preview_unavailable || !sameRef(channel.preview?.ref, channel.next?.ref)
    ? null
    : channel.preview;
  // Only a Result item carries Result state.
  return item?.result ? item : null;
}

// connectedOwner reports whether the viewer is the connected Control Owner.
function connectedOwner(channel) {
  const owner = channel.control_owner;
  return Boolean(owner?.connected) && owner.account_id === channel.viewer_account_id;
}

// resultOffered reports whether the page shows an action for its Result.
function resultOffered(channel, action, item) {
  return connectedOwner(channel) && RESULT_ACTIONS[action].statuses.includes(item.result.status);
}

function resultActionKey(action, ref) {
  return `program-result-${action}-${refKey(ref)}`;
}

function itemLabel(item) {
  if (!item) return "None";
  return item.title || item.ref.kind.toLowerCase();
}

// backoffDelay doubles from one second up to max, with 20% jitter.
function backoffDelay(failures, random, max) {
  const base = Math.min(BACKOFF_BASE_MS * 2 ** failures, max);
  const jittered = base * (0.8 + 0.4 * random());
  return Math.min(Math.round(jittered), max);
}

function retryDelay(failures, random) {
  return backoffDelay(failures, random, READ_RETRY_MAX_MS);
}

function streamDelay(failures, random) {
  return backoffDelay(failures, random, STREAM_RETRY_MAX_MS);
}

// mintCommandID returns the random part of a command ID. randomUUID exists
// only in a secure context; plain HTTP to a venue address is not one.
function mintCommandID(crypto) {
  if (typeof crypto.randomUUID === "function") return crypto.randomUUID();
  const bytes = new Uint8Array(16);
  crypto.getRandomValues(bytes);
  return [...bytes].map((byte) => byte.toString(16).padStart(2, "0")).join("");
}

function createConsole(env) {
  const document = env.document;
  const eventId = Number(document.body.dataset.eventId);
  const sessionId = Number(document.body.dataset.sessionId);
  const build = document.querySelector('meta[name="beamers-build"]').content;
  const node = (selector) => document.querySelector(selector);

  const state = {
    channel: null,
    lastBody: "",
    readSequence: 0,
    readOutstanding: false,
    readAgain: false,
    readFailures: 0,
    retryTimer: null,
    revealTimer: null,
    stream: null,
    streamTimer: null,
    streamFailures: 0,
    // epoch and account are the Account epoch; see "Account epoch" below.
    epoch: 0,
    account: undefined,
    signIn: false,
    pending: new Map(),
    inFlight: new Set(),
    notice: "",
  };

  function pendingKey(accountId, actionKey) {
    return `${accountId}|${actionKey}`;
  }

  // ---- Account epoch ----
  //
  // The console shows and sends only for the Account of the current epoch.
  //
  // Guarantee: once a read, a stream event or a command answer shows that
  // another Account is signed in, the console hides the pending commands
  // of the earlier Account and never sends them.
  // Accepted limit: the console learns of a sign-in in another tab only
  // from its next read or stream event. A command sent before then names
  // the earlier Account in expected_account_id; the server refuses it
  // before the service runs, and that refusal suspends the page. The
  // console promises nothing beyond that.
  //
  // 1. Reads are ordered by a sequence number. Only the result of the
  //    newest started read is applied, success or refusal, in any epoch;
  //    the result of an older read is dropped. A resume therefore comes
  //    only from the newest read. Each advance from a live epoch starts a
  //    read, and each other advance comes from the newest read, so no
  //    read of an earlier epoch is ever applied.
  //    A trigger that only means that the channel changed (a stream
  //    event, a Reveal tick, a retry, a command answer) does not supersede
  //    an outstanding read. It asks for one more read (requestRead), and
  //    when the outstanding read settles, one trailing read starts. A
  //    read that starts covers every request made before it. Only the
  //    start of the console, a page that becomes visible (another Account
  //    can have signed in meanwhile) and an advance from a live epoch
  //    start a superseding read.
  //    No stall: a dropped result has a newer read that is outstanding;
  //    a settled newest read starts the trailing read, or its result has
  //    started a read or scheduled a retry. No starvation: a stream event
  //    never supersedes, a page becomes visible only by an operator
  //    action, and an advance from a live epoch closes the stream. So at
  //    any rate of stream events, one read result is applied in each read
  //    latency.
  // 2. Each stream and each command attempt records the epoch in which it
  //    starts. A stream event of an earlier epoch is dropped. A command
  //    answer of an earlier epoch settles only its own entry: it never
  //    changes the shared notice, never reloads the page and never
  //    advances the epoch. A late answer of a command of the current
  //    Account asks for a read, so an entry that it left uncertain
  //    becomes dismissible.
  // 3. The epoch advances on each event that can mean another Account:
  //    - a refusal of a read in ACCOUNT_REFUSAL_CODES, or an
  //      account_mismatch or unauthenticated answer of a command, in the
  //      current epoch: the new epoch has no Account (suspendEpoch). A
  //      command handler compares the expected Account first, so any
  //      other refusal of a command comes from the same Account;
  //    - a successful read or a stream event that names another Account
  //      than the epoch: the new epoch has no Account (suspendEpoch);
  //    - a successful read of an epoch without an Account: the new epoch
  //      belongs to the Account that the read names (resumeEpoch).
  // 4. Each advance closes the stream. An epoch without an Account
  //    disables the controls, hides the pending commands and reads again.
  // 5. A stream opens only in an epoch with an Account, and each of its
  //    events must name that Account, so each stream belongs to one epoch
  //    and one Account. An event that names another Account suspends the
  //    epoch (rule 3). At most one stream is open.
  // 6. A pending command belongs to the Account that made it. Only that
  //    Account, in a live epoch, shows it or sends it.

  // suspended reports whether the epoch has no Account.
  function suspended() {
    return state.account === undefined;
  }

  function advanceEpoch(account) {
    state.epoch++;
    state.account = account;
    closeStream();
  }

  // suspendEpoch starts an epoch without an Account. A live console reads
  // again at once; a suspended one waits for its retry delay, so repeated
  // refusals cannot loop.
  function suspendEpoch(message, signIn) {
    const wasLive = !suspended();
    advanceEpoch(undefined);
    state.signIn = signIn;
    state.notice = message;
    renderControls();
    renderPending();
    if (wasLive) {
      read();
    } else {
      scheduleRetry();
    }
  }

  // resumeEpoch starts an epoch for the Account of a successful read of a
  // suspended epoch, and opens the stream of that epoch.
  function resumeEpoch(account) {
    advanceEpoch(account);
    state.signIn = false;
    state.notice = "";
    openStream();
  }

  // Pending entries of another Account stay in memory, hidden, and are
  // never sent.
  function visiblePending() {
    if (suspended()) return [];
    return [...state.pending.values()].filter((entry) => entry.accountId === state.account);
  }

  function pendingFor(actionKey) {
    if (suspended()) return undefined;
    return state.pending.get(pendingKey(state.account, actionKey));
  }

  function sendable(entry) {
    return !suspended() && !entry.final && entry.accountId === state.account;
  }

  // ---- Reads ----

  async function read() {
    const sequence = ++state.readSequence;
    const epoch = state.epoch;
    state.readOutstanding = true;
    state.readAgain = false;
    let response;
    let body;
    try {
      response = await env.fetch(
        `/crew/program/${sessionId}/channel?event_id=${eventId}`,
        {
          method: "GET",
          credentials: "same-origin",
          headers: {"Accept": "application/json", "X-Beamers-Build": build},
          signal: env.timeoutSignal(ATTEMPT_TIMEOUT_MS),
        },
      );
      body = await response.json().catch(() => null);
    } catch {
      response = null;
    }
    // Rule 1: only the newest started read is applied.
    if (sequence !== state.readSequence) return;
    state.readOutstanding = false;
    applyRead(sequence, epoch, response, body);
    // Rule 1: one trailing read covers the changes that came meanwhile. A
    // read that the result started has cleared readAgain, and a scheduled
    // retry covers them with its backoff.
    if (state.readAgain && state.retryTimer === null) read();
  }

  // requestRead asks for a read because the channel changed (rule 1). It
  // never supersedes an outstanding read.
  function requestRead() {
    if (state.readOutstanding) {
      state.readAgain = true;
      return;
    }
    read();
  }

  function applyRead(sequence, epoch, response, body) {
    const valid = response?.status === 200 && typeof body?.channel === "object" &&
      body.channel !== null && Number.isInteger(body.channel.viewer_account_id);
    if (!valid) {
      if (response) readRefused(response, body);
      // An advance of the epoch has already read again or scheduled a read.
      if (epoch === state.epoch) scheduleRetry();
      return;
    }
    const viewer = body.channel.viewer_account_id;
    // Rule 3: a read that names another Account suspends the console.
    if (!suspended() && viewer !== state.account) {
      suspendEpoch("Another Account is signed in.", false);
      return;
    }
    state.readFailures = 0;
    if (state.retryTimer !== null) {
      env.clearTimeout(state.retryTimer);
      state.retryTimer = null;
    }
    if (suspended()) resumeEpoch(viewer);
    adopt(body.channel, sequence);
  }

  function readRefused(response, body) {
    if (body?.code === "reload_required") {
      reloadOnce(response);
      return;
    }
    if (ACCOUNT_REFUSAL_CODES.has(body?.code)) {
      const signIn = body.code === "unauthenticated";
      const message = signIn ? "Sign in again."
        : typeof body.message === "string" ? body.message : "Program control not permitted";
      suspendEpoch(message, signIn);
      return;
    }
    // A suspended page shows why the fresh read was refused.
    if (suspended() && typeof body?.message === "string") {
      state.notice = body.message;
      renderNotice();
    }
  }

  function scheduleRetry() {
    if (state.retryTimer !== null) return;
    const delay = retryDelay(state.readFailures, env.random);
    state.readFailures++;
    state.retryTimer = env.setTimeout(() => {
      state.retryTimer = null;
      requestRead();
    }, delay);
  }

  function adopt(channel, sequence) {
    const encoded = JSON.stringify(channel);
    const changed = encoded !== state.lastBody;
    state.lastBody = encoded;
    state.channel = channel;
    // An entry that is still uncertain after a later read can be
    // dismissed, so it cannot hold its action key for ever.
    for (const entry of state.pending.values()) {
      if (entry.uncertain && entry.uncertainSequence < sequence) entry.dismissible = true;
    }
    if (changed) renderChannel();
    renderControls();
    renderPending();
    scheduleRevealRead();
  }

  // A Reveal completes by server time, and no notification marks it. While
  // Program Output is Revealing and the page is visible, the page reads
  // once a second.
  function scheduleRevealRead() {
    const revealing = state.channel?.program_output?.result?.status === "Revealing";
    if (!revealing || document.hidden || state.revealTimer !== null) return;
    state.revealTimer = env.setTimeout(() => {
      state.revealTimer = null;
      if (!document.hidden) requestRead();
    }, REVEALING_READ_MS);
  }

  // ---- Stream ----

  // openStream holds at most one EventSource, for the Account of the
  // current epoch (rule 5). Each invalidation, and the one sent on
  // connect, triggers a read.
  function openStream() {
    closeStream();
    const epoch = state.epoch;
    const events = new env.EventSource(`/crew/program/${sessionId}/events?event_id=${eventId}`);
    state.stream = events;
    const current = () => epoch === state.epoch && state.stream === events;
    events.addEventListener("invalidate", (event) => {
      if (!current()) return;
      // Rule 5: the server binds the stream to the Account of the cookie
      // when it connects, and names that Account in each event.
      if (streamAccount(event) !== state.account) {
        suspendEpoch("Another Account is signed in.", false);
        return;
      }
      state.streamFailures = 0;
      requestRead();
    });
    events.addEventListener("error", () => {
      if (!current()) return;
      // A non-200 answer closes an EventSource for good.
      if (events.readyState === EVENT_SOURCE_CLOSED) {
        scheduleStream();
        return;
      }
      state.notice = "Program stream reconnecting…";
      renderNotice();
    });
  }

  // streamAccount gives the Account that an invalidation names, or
  // undefined.
  function streamAccount(event) {
    try {
      return JSON.parse(event.data).account_id;
    } catch {
      return undefined;
    }
  }

  // scheduleStream recreates a closed stream later in the same epoch. An
  // advance of the epoch clears the timer.
  function scheduleStream() {
    if (state.streamTimer !== null) return;
    const delay = streamDelay(state.streamFailures, env.random);
    state.streamFailures++;
    state.streamTimer = env.setTimeout(() => {
      state.streamTimer = null;
      openStream();
    }, delay);
  }

  function closeStream() {
    if (state.streamTimer !== null) {
      env.clearTimeout(state.streamTimer);
      state.streamTimer = null;
    }
    state.stream?.close();
    state.stream = null;
  }

  // ---- Commands ----

  function guards(channel, commandId) {
    return {
      event_id: eventId,
      command_id: commandId,
      expected_account_id: channel.viewer_account_id,
      expected_control_state_revision: channel.control_state_revision,
      control_generation: channel.control_generation,
    };
  }

  // command runs one operator intent under its action key. An entry that is
  // already pending sends its stored bytes and never mints a new command.
  async function command(actionKey, label, route, makeBody) {
    if (!state.channel || suspended()) return;
    let entry = pendingFor(actionKey);
    if (!entry) {
      const commandId = `program-${route}-${mintCommandID(env.crypto)}`;
      const body = makeBody(commandId);
      if (body === null) return;
      entry = {
        actionKey, label, route, commandId,
        accountId: state.account,
        body: JSON.stringify(body), uncertain: false,
      };
      state.pending.set(pendingKey(entry.accountId, actionKey), entry);
    }
    await attempt(entry);
  }

  async function attempt(entry) {
    if (state.inFlight.has(entry.commandId) || !sendable(entry)) return;
    const epoch = state.epoch;
    state.inFlight.add(entry.commandId);
    renderPending();
    renderControls();
    let answer;
    let response;
    try {
      response = await env.fetch(`/crew/program/${sessionId}/${entry.route}`, {
        method: "POST",
        credentials: "same-origin",
        headers: {
          "Accept": "application/json",
          "Content-Type": "application/json",
          "X-Beamers-Build": build,
        },
        body: entry.body,
        signal: env.timeoutSignal(ATTEMPT_TIMEOUT_MS),
      });
      const text = await response.text();
      let body = null;
      try {
        body = text === "" ? null : JSON.parse(text);
      } catch {
        body = null;
      }
      answer = {status: response.status, body};
    } catch {
      answer = {thrown: true};
    }
    state.inFlight.delete(entry.commandId);
    settle(entry, classifyAnswer(answer), response, epoch);
    if (epoch === state.epoch) {
      requestRead();
    } else if (entry.accountId === state.account) {
      // Rule 2: a late answer of a command of the current Account needs a
      // read that starts after it, so an entry that the answer left
      // uncertain becomes dismissible. An outstanding read can cancel the
      // retry timer, so it gets a trailing read. A retry timer alone
      // keeps its backoff.
      if (state.readOutstanding) {
        state.readAgain = true;
      } else if (state.retryTimer === null) {
        read();
      }
    }
  }

  // settle applies the outcome of one attempt to its entry. Only an answer
  // of the current epoch can change the notice, reload the page or
  // suspend the console (rule 2).
  function settle(entry, outcome, response, epoch) {
    const current = epoch === state.epoch;
    const key = pendingKey(entry.accountId, entry.actionKey);
    // A late answer of an older command under the same key changes nothing.
    if (state.pending.get(key)?.commandId !== entry.commandId) {
      renderControls();
      renderPending();
      return;
    }
    switch (outcome.kind) {
      case "resolved":
        // A refusal under another generation proves nothing about an
        // earlier attempt, which a Restore may have removed together with
        // its receipt. A replayed refusal does not prove it either: its
        // receipt can come from a retry after the Restore whose answer was
        // also lost.
        if (entry.uncertain && outcome.code !== undefined && outcome.generationChanged) {
          unknownOutcome(entry, outcome.message);
          break;
        }
        state.pending.delete(key);
        if (current) state.notice = outcome.message ?? "";
        break;
      case "refused":
        if (entry.uncertain) {
          unknownOutcome(entry, outcome.message);
          // Retry stays available, except after reload_required.
          entry.final = outcome.code === "reload_required";
        } else {
          state.pending.delete(key);
          if (current) state.notice = outcome.message;
        }
        if (outcome.code === "reload_required" && current) reloadOnce(response);
        break;
      case "account":
        // Nothing of the command ran; the entry stays as it was.
        if (current) {
          suspendEpoch(outcome.message, false);
          return;
        }
        break;
      default:
        entry.uncertain = true;
        entry.uncertainSequence = state.readSequence;
        entry.message = outcome.message ?? "No answer; the outcome is not known yet.";
        if (outcome.code === "unauthenticated" && current) {
          suspendEpoch("Sign in again.", true);
          return;
        }
    }
    renderPending();
    renderControls();
  }

  function unknownOutcome(entry, message) {
    entry.outcomeUnknown = true;
    entry.final = true;
    entry.message = message;
  }

  // reloadOnce reloads for a new server build. The flag stops a reload
  // loop and is the only value that the page stores.
  function reloadOnce(response) {
    const serverBuild = response?.headers?.get?.("X-Beamers-Build") ?? "";
    const guard = `${build}|${serverBuild}`;
    try {
      if (env.sessionStorage.getItem(RELOAD_KEY) !== guard) {
        env.sessionStorage.setItem(RELOAD_KEY, guard);
        env.reload();
        return;
      }
    } catch {
      // Without the flag a reload could loop; show the notice instead.
    }
    state.notice = "Reload required";
    renderNotice();
  }

  function dismiss(entry) {
    const key = pendingKey(entry.accountId, entry.actionKey);
    if (state.pending.get(key)?.commandId !== entry.commandId) return;
    state.pending.delete(key);
    state.notice = `Dismissed; the outcome of ${entry.label} is not known.`;
    renderPending();
    renderControls();
  }

  function changeControl(domAction) {
    const action = CONTROL_ACTIONS[domAction];
    if (!action || !state.channel || suspended()) return Promise.resolve();
    const actionKey = `program-control-${action}`;
    const repeat = pendingFor(actionKey) !== undefined;
    // Disconnect marks presence only, so only the connected owner sends it.
    if (!repeat && action === "Disconnect" && !connectedOwner(state.channel)) {
      return Promise.resolve();
    }
    // A repeat sends the stored bytes and asks nothing again.
    if (!repeat && action === "Takeover" &&
        !env.confirm("Take control from the current owner?")) {
      return Promise.resolve();
    }
    return command(actionKey, CONTROL_LABELS[action], "control", (commandId) => ({
      ...guards(state.channel, commandId),
      action,
      confirmed: action === "Takeover",
    }));
  }

  // actOnResult sends one Result action for the Result that the page
  // shows now. Its action key names the complete item reference, so an
  // action on another Result is a new command.
  function actOnResult(action) {
    if (!state.channel || suspended()) return Promise.resolve();
    const item = resultTarget(state.channel, action);
    if (!item) return Promise.resolve();
    const actionKey = resultActionKey(action, item.ref);
    const repeat = pendingFor(actionKey) !== undefined;
    if (!repeat && !resultOffered(state.channel, action, item)) return Promise.resolve();
    // A repeat sends the stored bytes and asks nothing again.
    if (!repeat && action === "SkipFromStage" && !env.confirm(
      `Skip ${itemLabel(item)} (position ${item.ref.result?.display_order}) from stage? ` +
        "It is still published at ceremony end.",
    )) {
      return Promise.resolve();
    }
    return command(
      actionKey,
      `${RESULT_ACTIONS[action].label} ${itemLabel(item)}`,
      "result-action",
      (commandId) => ({
        ...guards(state.channel, commandId),
        action,
        item: item.ref,
        expected_program_revision: state.channel.live_state_revision,
      }),
    );
  }

  function selectPreview(item) {
    return command(
      `program-preview-${refKey(item.ref)}`,
      `Preview ${itemLabel(item)}`,
      "select-preview",
      (commandId) => ({...guards(state.channel, commandId), item: item.ref}),
    );
  }

  // take reads nothing before the command: the Entry Order guard comes
  // from the channel that the operator sees.
  function take() {
    return command("program-take", "Take", "take", (commandId) => {
      const channel = state.channel;
      const preview = channel.preview;
      if (!preview || channel.preview_unavailable) return null;
      const body = {
        ...guards(channel, commandId),
        preview: preview.ref,
        expected_live_state_revision: channel.live_state_revision,
      };
      if (preview.ref.kind === "Entry" && channel.entry_order) {
        body.expected_entry_order_revision = channel.entry_order.revision;
        body.entry_order_fingerprint = channel.entry_order.fingerprint;
      }
      return body;
    });
  }

  function deferEntry() {
    return command("program-defer", "Defer", "defer-entry", (commandId) => {
      const channel = state.channel;
      const next = channel.next;
      if (next?.ref.kind !== "Entry" || next.ref.retry || next.entry_revision === undefined) {
        return null;
      }
      return {
        ...guards(channel, commandId),
        entry_id: next.ref.entry_id,
        expected_entry_revision: next.entry_revision,
        expected_program_revision: channel.live_state_revision,
      };
    });
  }

  // ---- Rendering ----

  function renderChannel() {
    const channel = state.channel;
    const fields = {
      previous: channel.previous,
      current: channel.current,
      next: channel.next,
      preview: channel.preview,
      programOutput: channel.program_output,
    };
    for (const [field, item] of Object.entries(fields)) {
      const target = node(`[data-item="${field}"]`);
      target.textContent = field === "preview" && channel.preview_unavailable
        ? "Preview unavailable"
        : itemLabel(item);
      if (field === "programOutput") {
        target.dataset.kind = item ? DOM_ITEM_KINDS[item.ref.kind] ?? "" : "";
        target.dataset.entryId = item?.ref.entry_id === undefined ? "" : String(item.ref.entry_id);
        target.dataset.revision = String(channel.live_state_revision);
      }
    }
    const owner = channel.control_owner;
    node("#owner").textContent = owner
      ? `${owner.name} · ${owner.connected ? "connected" : "disconnected"}`
      : "Unowned";
    const requester = channel.handover_requester;
    node("#handover-requester").textContent = requester
      ? `Handover requested by ${requester.name} · ${requester.connected ? "connected" : "disconnected"}`
      : "No handover request";
    renderItems(channel);
    renderDisplays(channel);
    node("#connection-status").textContent =
      `Live revision ${channel.live_state_revision}; control revision ${channel.control_state_revision}`;
  }

  // renderItems rebuilds the selection buttons and keeps keyboard focus on
  // the button of the same item.
  function renderItems(channel) {
    const items = node("#program-items");
    const focused = document.activeElement?.dataset?.ref;
    let restore = null;
    const shown = [channel.previous, channel.current, channel.program_output];
    items.replaceChildren(...(channel.items ?? []).map((item) => {
      const button = document.createElement("button");
      button.type = "button";
      button.textContent = itemLabel(item);
      button.dataset.ref = refKey(item.ref);
      const replay = item.ref.kind === "Entry" && shown.some((other) => sameRef(other?.ref, item.ref));
      button.setAttribute("aria-label", `${replay ? "Replay" : "Preview"} ${itemLabel(item)}`);
      button.setAttribute("aria-pressed", String(sameRef(channel.preview?.ref, item.ref)));
      button.addEventListener("click", () => selectPreview(item).catch(showError));
      if (button.dataset.ref === focused) restore = button;
      return button;
    }));
    restore?.focus();
  }

  function renderDisplays(channel) {
    const displays = node("#displays");
    displays.replaceChildren(...(channel.consuming_displays ?? []).map((display) => {
      const item = document.createElement("li");
      item.dataset.displayId = String(display.display_id);
      item.dataset.delivery = display.delivery_state;
      item.textContent = `${display.name}: ${display.delivery_state}`;
      return item;
    }));
    if (!channel.consuming_displays?.length) {
      const item = document.createElement("li");
      item.textContent = "No Displays consume this channel.";
      displays.append(item);
    }
  }

  // entryBlocked reports whether the button of a pending entry sends
  // nothing now.
  function entryBlocked(entry) {
    return state.inFlight.has(entry.commandId) || !sendable(entry);
  }

  function renderControls() {
    const channel = state.channel;
    if (!channel) return;
    for (const button of document.querySelectorAll("[data-control-action]")) {
      const action = CONTROL_ACTIONS[button.dataset.controlAction];
      const pending = pendingFor(`program-control-${action}`);
      button.textContent = pending ? `Retry exact ${CONTROL_LABELS[action]}` : CONTROL_LABELS[action];
      button.disabled = suspended() || (pending !== undefined && entryBlocked(pending));
      if (action === "Disconnect") {
        button.hidden = pending === undefined && !connectedOwner(channel);
        node("#disconnect-hint").hidden = button.hidden;
      }
    }
    for (const button of node("#program-items").children) button.disabled = suspended();
    renderResultControls(channel);
    const takeButton = node("#take");
    const pendingTake = pendingFor("program-take");
    takeButton.textContent = pendingTake ? "Retry exact Take" : "Take Preview";
    takeButton.disabled = suspended() || (pendingTake
      ? entryBlocked(pendingTake)
      : !channel.preview || channel.preview_unavailable);
    const deferButton = node("#defer");
    const pendingDefer = pendingFor("program-defer");
    const deferrable = channel.next?.ref.kind === "Entry" && !channel.next.ref.retry;
    deferButton.hidden = !pendingDefer && !deferrable;
    deferButton.textContent = pendingDefer
      ? "Retry exact Defer"
      : deferrable
      ? `Defer ${itemLabel(channel.next)}`
      : "Defer current Entry";
    deferButton.disabled = suspended() || (pendingDefer !== undefined && entryBlocked(pendingDefer));
  }

  // renderResultControls shows each Result action that applies to the
  // Result on stage, and the retry of a pending one.
  function renderResultControls(channel) {
    for (const button of document.querySelectorAll("[data-result-action]")) {
      const action = button.dataset.resultAction;
      const item = resultTarget(channel, action);
      const pending = item ? pendingFor(resultActionKey(action, item.ref)) : undefined;
      // A pending action whose Result moved on keeps its retry in the
      // Pending commands region only.
      button.hidden = !(item && resultOffered(channel, action, item));
      button.textContent = pending
        ? `Retry exact ${pending.label}`
        : `${RESULT_ACTIONS[action].label}${item ? ` ${itemLabel(item)}` : ""}`;
      button.disabled = suspended() || (pending !== undefined && entryBlocked(pending));
    }
  }

  // renderNotice writes the notice outside the Pending commands region, so
  // a suspended page still shows it.
  function renderNotice() {
    const notice = node("#program-notice");
    notice.replaceChildren(document.createTextNode(state.notice));
    if (state.signIn) {
      const link = document.createElement("a");
      link.href = "/sign-in";
      link.textContent = "Sign in";
      notice.append(" ", link);
    }
  }

  // renderPending shows every unresolved command of the viewer, so a
  // command stays retryable after its ordinary button is hidden. A
  // suspended page hides the region.
  function renderPending() {
    renderNotice();
    node("#pending-region").hidden = suspended();
    const shown = visiblePending();
    node("#pending-commands").replaceChildren(...shown.map((entry) => {
      const item = document.createElement("li");
      item.dataset.commandId = entry.commandId;
      const status = entry.outcomeUnknown
        ? UNKNOWN_OUTCOME
        : state.inFlight.has(entry.commandId)
        ? "sending"
        : "no answer yet";
      item.append(`${entry.label}: ${status}`);
      if (entry.message) item.append(` (${entry.message})`);
      if (!entry.final) {
        const retry = document.createElement("button");
        retry.type = "button";
        retry.textContent = `Retry exact ${entry.label}`;
        retry.disabled = entryBlocked(entry);
        retry.addEventListener("click", () => attempt(entry).catch(showError));
        item.append(" ", retry);
      }
      if (entry.outcomeUnknown || (entry.dismissible && !state.inFlight.has(entry.commandId))) {
        const dismissButton = document.createElement("button");
        dismissButton.type = "button";
        dismissButton.textContent = "Dismiss";
        dismissButton.addEventListener("click", () => dismiss(entry));
        item.append(" ", dismissButton);
      }
      return item;
    }));
  }

  function showError() {
    state.notice = "The console hit an error; read the channel again.";
    renderNotice();
  }

  function start() {
    // The stream opens when the first read names the Account (rule 5).
    env.addVisibilityListener(() => {
      if (document.hidden) return;
      // Rule 1: another Account can have signed in while the page was
      // hidden, so this read supersedes an outstanding one.
      read();
    });
    for (const button of document.querySelectorAll("[data-control-action]")) {
      button.addEventListener("click", () => changeControl(button.dataset.controlAction).catch(showError));
    }
    for (const button of document.querySelectorAll("[data-result-action]")) {
      button.addEventListener("click", () => actOnResult(button.dataset.resultAction).catch(showError));
    }
    node("#take").addEventListener("click", () => take().catch(showError));
    node("#defer").addEventListener("click", () => deferEntry().catch(showError));
    env.addBeforeUnloadListener((event) => {
      const owner = state.channel?.control_owner;
      if (owner?.connected && owner.account_id === state.account) event.preventDefault();
    });
    return read();
  }

  return {start, read, take, deferEntry, selectPreview, changeControl, actOnResult, state, attempt, dismiss};
}

function browserEnvironment() {
  return {
    document,
    fetch: (url, options) => fetch(url, options),
    // A browser that denies storage throws on access, so each call reads
    // it inside the guard of reloadOnce.
    sessionStorage: {
      getItem: (key) => window.sessionStorage.getItem(key),
      setItem: (key, value) => window.sessionStorage.setItem(key, value),
    },
    setTimeout: (callback, delay) => window.setTimeout(callback, delay),
    clearTimeout: (timer) => window.clearTimeout(timer),
    timeoutSignal: (delay) => AbortSignal.timeout(delay),
    random: () => Math.random(),
    crypto: window.crypto,
    confirm: (message) => window.confirm(message),
    reload: () => window.location.reload(),
    EventSource: window.EventSource,
    addVisibilityListener: (listener) => document.addEventListener("visibilitychange", listener),
    addBeforeUnloadListener: (listener) => window.addEventListener("beforeunload", listener),
  };
}

if (globalThis.programControlTestHook === undefined) {
  createConsole(browserEnvironment()).start();
}
