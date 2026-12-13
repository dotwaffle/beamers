"use strict";

// Program control console. It reads the channel and sends commands through
// the Program control JSON routes. A command keeps its command ID and its
// exact request bytes in the memory of this page until an answer proves
// its outcome, so the operator can repeat it safely. A reload forgets
// every pending command.

// The DOM keeps the Protocol Buffer names that the browser certification
// compares with Display evidence. The JSON routes use the domain names.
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
// Codes of a channel read that the signed-in Account may not make.
const READ_SUSPEND_CODES = new Set(["permission_denied", "not_found"]);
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
    adoptedSequence: 0,
    readFailures: 0,
    retryTimer: null,
    revealTimer: null,
    stream: null,
    streamTimer: null,
    streamFailures: 0,
    // epoch changes when the signed-in Account may have changed. A read
    // of an earlier epoch is never adopted.
    epoch: 0,
    suspended: false,
    signIn: false,
    pending: new Map(),
    inFlight: new Set(),
    notice: "",
  };

  function pendingKey(accountId, actionKey) {
    return `${accountId}|${actionKey}`;
  }

  function viewerAccount() {
    return state.channel?.viewer_account_id;
  }

  // Pending entries of another Account stay in memory, hidden, and are
  // never sent.
  function visiblePending() {
    const viewer = viewerAccount();
    if (viewer === undefined) return [];
    return [...state.pending.values()].filter((entry) => entry.accountId === viewer);
  }

  function pendingFor(actionKey) {
    const viewer = viewerAccount();
    if (viewer === undefined) return undefined;
    return state.pending.get(pendingKey(viewer, actionKey));
  }

  function sendable(entry) {
    return !state.suspended && !entry.final && entry.accountId === viewerAccount();
  }

  // ---- Reads ----

  async function read() {
    const sequence = ++state.readSequence;
    const epoch = state.epoch;
    let body;
    try {
      const response = await env.fetch(
        `/crew/program/${sessionId}/channel?event_id=${eventId}`,
        {
          method: "GET",
          credentials: "same-origin",
          headers: {"Accept": "application/json", "X-Beamers-Build": build},
          signal: env.timeoutSignal(ATTEMPT_TIMEOUT_MS),
        },
      );
      body = await response.json().catch(() => null);
      if (response.status !== 200 || typeof body?.channel !== "object" || body.channel === null) {
        readRefused(response, body, epoch);
        throw new Error("channel read failed");
      }
    } catch {
      if (sequence > state.adoptedSequence) scheduleRetry();
      return;
    }
    if (epoch !== state.epoch || sequence <= state.adoptedSequence) return;
    state.adoptedSequence = sequence;
    state.readFailures = 0;
    if (state.retryTimer !== null) {
      env.clearTimeout(state.retryTimer);
      state.retryTimer = null;
    }
    adopt(body.channel, sequence);
  }

  function readRefused(response, body, epoch) {
    if (epoch !== state.epoch) return;
    if (body?.code === "reload_required") reloadOnce(response);
    if (body?.code === "unauthenticated" && !state.suspended) {
      suspend("Sign in again.", true);
      return;
    }
    // Another Account can be signed in now, so a refused read suspends the
    // page like an Account mismatch.
    if (READ_SUSPEND_CODES.has(body?.code) && !state.suspended) {
      suspend(typeof body.message === "string" ? body.message : "Program control not permitted", false);
      return;
    }
    // A suspended page shows why the fresh read was refused.
    if (state.suspended && typeof body?.message === "string") {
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
      read();
    }, delay);
  }

  function adopt(channel, sequence) {
    const encoded = JSON.stringify(channel);
    const changed = encoded !== state.lastBody;
    const previousViewer = viewerAccount();
    state.lastBody = encoded;
    state.channel = channel;
    // An entry that is still uncertain after a later read can be
    // dismissed, so it cannot hold its action key for ever.
    for (const entry of state.pending.values()) {
      if (entry.uncertain && entry.uncertainSequence < sequence) entry.dismissible = true;
    }
    if (state.suspended) {
      resume();
    } else if (previousViewer !== undefined && previousViewer !== channel.viewer_account_id) {
      // The stream of the earlier Account marks that Account connected.
      // The pending commands of that Account stay hidden and unsent.
      openStream();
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
      if (!document.hidden) read();
    }, REVEALING_READ_MS);
  }

  // ---- Stream ----

  // openStream holds at most one EventSource. Each invalidation, and the
  // one sent on connect, triggers a read.
  function openStream() {
    closeStream();
    const events = new env.EventSource(`/crew/program/${sessionId}/events?event_id=${eventId}`);
    state.stream = events;
    events.addEventListener("invalidate", () => {
      if (state.stream !== events) return;
      state.streamFailures = 0;
      read();
    });
    events.addEventListener("error", () => {
      if (state.stream !== events) return;
      // A non-200 answer closes an EventSource for good.
      if (events.readyState === EVENT_SOURCE_CLOSED) {
        scheduleStream();
        return;
      }
      if (state.channel) {
        state.notice = "Program stream reconnecting…";
        renderNotice();
      }
    });
  }

  // scheduleStream recreates a closed stream later. A suspension clears
  // the timer, and the resume opens the stream.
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

  // ---- Account binding ----

  // suspend stops the page at once when the signed-in Account may have
  // changed. It resumes only after a read of the new epoch succeeds.
  function suspend(message, signIn) {
    state.epoch++;
    state.suspended = true;
    state.signIn = signIn;
    state.notice = message;
    closeStream();
    renderControls();
    renderPending();
    read();
  }

  function resume() {
    state.suspended = false;
    state.signIn = false;
    state.notice = "";
    openStream();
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
    if (!state.channel || state.suspended) return;
    let entry = pendingFor(actionKey);
    if (!entry) {
      const commandId = `program-${route}-${mintCommandID(env.crypto)}`;
      const body = makeBody(commandId);
      if (body === null) return;
      entry = {
        actionKey, label, route, commandId,
        accountId: viewerAccount(),
        body: JSON.stringify(body), uncertain: false,
      };
      state.pending.set(pendingKey(entry.accountId, actionKey), entry);
    }
    await attempt(entry);
  }

  async function attempt(entry) {
    if (state.inFlight.has(entry.commandId) || !sendable(entry)) return;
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
    settle(entry, classifyAnswer(answer), response);
    read();
  }

  // settle applies the outcome of one attempt to its entry.
  function settle(entry, outcome, response) {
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
        state.notice = outcome.message ?? "";
        break;
      case "refused":
        if (entry.uncertain) {
          unknownOutcome(entry, outcome.message);
          // Retry stays available, except after reload_required.
          entry.final = outcome.code === "reload_required";
        } else {
          state.pending.delete(key);
          state.notice = outcome.message;
        }
        if (outcome.code === "reload_required") reloadOnce(response);
        break;
      case "account":
        // Nothing of the command ran; the entry stays as it was.
        suspend(outcome.message, false);
        return;
      default:
        entry.uncertain = true;
        entry.uncertainSequence = state.readSequence;
        entry.message = outcome.message ?? "No answer; the outcome is not known yet.";
        if (outcome.code === "unauthenticated") {
          suspend("Sign in again.", true);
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
    if (!action || !state.channel || state.suspended) return Promise.resolve();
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
    if (!state.channel || state.suspended) return Promise.resolve();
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
      button.disabled = state.suspended || (pending !== undefined && entryBlocked(pending));
      if (action === "Disconnect") {
        button.hidden = pending === undefined && !connectedOwner(channel);
        node("#disconnect-hint").hidden = button.hidden;
      }
    }
    for (const button of node("#program-items").children) button.disabled = state.suspended;
    renderResultControls(channel);
    const takeButton = node("#take");
    const pendingTake = pendingFor("program-take");
    takeButton.textContent = pendingTake ? "Retry exact Take" : "Take Preview";
    takeButton.disabled = state.suspended || (pendingTake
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
    deferButton.disabled = state.suspended || (pendingDefer !== undefined && entryBlocked(pendingDefer));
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
      button.disabled = state.suspended || (pending !== undefined && entryBlocked(pending));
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
    node("#pending-region").hidden = state.suspended;
    const shown = state.suspended ? [] : visiblePending();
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
    // The stream opens first; the page does not wait for the first read.
    openStream();
    env.addVisibilityListener(() => {
      if (document.hidden) return;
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
      if (owner?.connected && owner.account_id === viewerAccount()) event.preventDefault();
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
