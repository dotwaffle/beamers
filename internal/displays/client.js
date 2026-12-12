// The Display client installs frames that the server renders (ADR 0064).
// It keeps the transport, the clock synchronization, the timers, the
// rotation, the acknowledgment, and the connection indicator. It never
// builds View markup.

const framePath = "/display/frame";
const acknowledgmentPath = "/display/acknowledgment";
const documentRoot = document.documentElement;
const expectedProtocol = documentRoot.dataset.protocolVersion;
const expectedAsset = documentRoot.dataset.assetVersion;
const expectedMarkup = documentRoot.dataset.markupVersion;
const frameRefreshMilliseconds = 10000;
const requestTimeoutMilliseconds = 5000;
const maximumBackoffMilliseconds = 15000;
const maximumClockUncertaintyMilliseconds = 250;
const reloadLoopWindowMilliseconds = 60000;
// A frame request at a boundary waits a margin and a jitter, so many
// Displays that share a boundary do not ask at the same instant. The margin
// and the jitter together never exceed boundaryDelayCapMilliseconds.
const boundaryMarginMilliseconds = 250;
const boundaryJitterMilliseconds = 250;
const boundaryDelayCapMilliseconds = 1000;
// A backward clock correction up to this size holds the shown time.
const clockHoldMilliseconds = 1000;
// A response that is already past its next refresh asks again after these
// delays, so a client clock that is ahead does not cause a request loop.
const skewGuardMilliseconds = [250, 500, 1000, 2000];
const failureLimit = 3;
// The server refuses a clock offset or uncertainty beyond 24 hours.
const maximumReportedClockMilliseconds = 24 * 60 * 60 * 1000;
// Browsers store a timer delay as a signed 32-bit integer, and a longer
// delay fires at once. A longer wait chains timers of this length.
const maximumTimerDelayMilliseconds = 2147483647;

// bindingContractVersion and bindingContract name the elements and the
// attributes that this client binds. They must equal the binding contract
// file of the markup version in testdata/binding-contract.
const bindingContractVersion = "beamers.display.markup.v1";
const bindingContract = [
  {selector: "time[data-display-clock]", attributes: {"data-time-zone": "zone"}},
  {
    selector: "time[data-stage-timer-clock]",
    attributes: {"data-timer-mode": "enum:countdown|elapsed", "data-timer-anchor": "time"},
  },
  {selector: "p[data-timer-direction]", attributes: {}},
  {selector: "p[data-timer-emphasis-label]", attributes: {}},
  {
    selector: "span[data-threshold-at]",
    attributes: {"data-threshold-at": "time", "data-threshold-emphasis": "enum:attention|urgent"},
  },
  {selector: "p[data-timer-adjustment-notice]", attributes: {"data-expires-at": "time"}},
  {selector: "section[data-widget=stage-timer]", attributes: {}},
  {selector: "div.display-progress", attributes: {"data-progress-start": "time", "data-progress-end": "time"}},
  {selector: "li.display-timeline-now", attributes: {"data-day-start": "time", "data-day-end": "time"}},
  {selector: "section[data-widget=rotation]", attributes: {"data-rotation-seconds": "positive"}},
  {selector: "article[data-rotation-page]", attributes: {"data-rotation-key": "key"}},
];

let clockReference = {
  serverMilliseconds: Date.now(),
  monotonicMilliseconds: performance.now(),
};
let clockFloor = -Infinity;
let clockOffsetMilliseconds = 0;
let clockSynchronized = false;
let clockUncertaintyMilliseconds = 0;

// onScreen is the frame on screen: its identity, digest, proof and next
// refresh. The entry document has only a digest.
let onScreen = {digest: ""};
let binding;
let rotationState = new Map();
let updateTimers = new Set();

let eventSource;
let eventSourceStreamId = "";
let streamConnected = false;
let updateFailing = false;
// maintenanceLatched keeps Stale on screen from the first maintenance
// answer until an authoritative answer that is not maintenance: a valid
// frame with status 200, a refused credential, or a preflight that names
// the available versions. Transport failures, retries, renderer failures
// and invalid frames keep it, and setConnection shows Stale while it is
// set. The client never reloads while it is set.
let maintenanceLatched = false;
const staleMessage = "Stale during maintenance. Retrying…";
// maintenanceAnswers counts maintenance answers. An authoritative answer
// clears the latch only when no maintenance answer arrived after its
// request started, so the later answer always decides.
let maintenanceAnswers = 0;
// acknowledgmentInFlight bounds the acknowledgment POSTs to one. A later
// proof waits in acknowledgmentQueued, and only the newest one is kept.
let acknowledgmentInFlight = false;
let acknowledgmentQueued;

let requestGeneration = 0;
let requestActive = false;
let requestPending = false;
let reloadActive = false;
let retryTimer;
let refreshTimer;
let boundaryTimer;
let boundaryDelay = 0;
// boundaryDeadline is the next refresh of the last accepted frame, in server
// time, until its timer fires. A fired boundary is consumed, so a response
// that is not accepted never arms it again.
let boundaryDeadline;

let recoveryAttempt = 0;
let authenticationFailures = 0;
let rendererFailures = 0;
let skewAttempt = 0;
let acknowledgmentRefusals = 0;

class MaintenanceError extends Error {}

class FrameRequestError extends Error {
  constructor(status) {
    super(`frame request failed: ${status}`);
    this.status = status;
  }
}

class RendererError extends Error {}

// requestFrame asks for the current frame. Requests are single-flight: a
// trigger during a request sets one pending flag, and the pending request
// runs after a successful completion. A failed request keeps the flag, and
// its retry serves it.
async function requestFrame() {
  if (reloadActive) {
    return;
  }
  if (requestActive) {
    requestPending = true;
    return;
  }
  requestActive = true;
  requestPending = false;
  clearTimeout(retryTimer);
  retryTimer = undefined;
  const generation = ++requestGeneration;
  let outcome;
  try {
    outcome = applyFrame(await fetchFrame(), generation);
  } catch (error) {
    outcome = frameFailure(error);
  }
  requestActive = false;
  completeRequest(outcome);
}

function completeRequest(outcome) {
  switch (outcome.kind) {
  case "accepted":
    if (requestPending) {
      void requestFrame();
    }
    return;
  case "dropped":
    ensureRefresh();
    if (requestPending) {
      void requestFrame();
    }
    return;
  case "expired":
    scheduleRetry(skewGuardMilliseconds[Math.min(skewAttempt, skewGuardMilliseconds.length - 1)]);
    skewAttempt++;
    return;
  case "incompatible":
    requestPending = false;
    void controlledReload(outcome.assetVersion, outcome.markupVersion);
    return;
  case "renderer":
    rendererFailures++;
    void reportRendererFailure();
    setUpdateFailing();
    if (rendererFailures >= failureLimit) {
      void controlledReload(outcome.assetVersion, outcome.markupVersion);
    } else {
      scheduleRetry();
    }
    return;
  case "maintenance":
    enterMaintenance();
    scheduleRetry();
    return;
  default:
    if (outcome.status === 401) {
      authenticationFailures++;
    }
    if (!updateFailing) {
      setConnection("disconnected", "Connection lost. Reconnecting…");
    }
    if (authenticationFailures >= failureLimit) {
      authenticationFailures = 0;
      void controlledReload();
    } else {
      scheduleRetry();
    }
  }
}

function frameFailure(error) {
  if (error instanceof MaintenanceError) {
    return {kind: "maintenance"};
  }
  if (error instanceof FrameRequestError) {
    return {kind: "failed", status: error.status};
  }
  return {kind: "failed"};
}

async function fetchFrame() {
  let latest = await fetchFrameOnce();
  if (clockSynchronized) {
    return latest;
  }
  // The first synchronization retries a noisy sample, and keeps the best
  // sample with the latest frame.
  let best = latest;
  for (let attempt = 0;
    attempt < 2 && best.uncertainty > maximumClockUncertaintyMilliseconds;
    attempt++) {
    latest = await fetchFrameOnce();
    if (latest.uncertainty < best.uncertainty) {
      best = latest;
    }
  }
  return {...best, frame: latest.frame};
}

async function fetchFrameOnce() {
  const startedAt = performance.now();
  const answersAtStart = maintenanceAnswers;
  const controller = new AbortController();
  const timeout = setTimeout(() => controller.abort(), requestTimeoutMilliseconds);
  try {
    const response = await fetch(framePath, {
      credentials: "same-origin",
      cache: "no-store",
      headers: {Accept: "application/json"},
      signal: controller.signal,
    });
    if (!response.ok) {
      if (maintenanceAnswer(response)) {
        throw new MaintenanceError();
      }
      if (response.status === 401) {
        leaveMaintenance(answersAtStart);
      }
      throw new FrameRequestError(response.status);
    }
    const frame = await response.json();
    const completedAt = performance.now();
    const elapsed = completedAt - startedAt;
    const serverTime = Date.parse(frame?.server_time);
    if (!Number.isFinite(serverTime) || !frameWellFormed(frame)) {
      throw new Error("frame response is invalid");
    }
    // The frame is consumed when its whole body is read.
    leaveMaintenance(answersAtStart);
    return {
      frame,
      offset: Math.round(serverTime - (Date.now() - (elapsed / 2))),
      uncertainty: Math.round(elapsed / 2),
      serverReference: serverTime + (elapsed / 2),
      monotonicReference: completedAt,
    };
  } finally {
    clearTimeout(timeout);
  }
}

function frameWellFormed(frame) {
  const identity = frame?.frame;
  return typeof frame.stream_id === "string" && frame.stream_id !== "" &&
    Number.isSafeInteger(frame.stream_position) &&
    typeof identity?.stream_id === "string" && identity.stream_id !== "" &&
    Number.isSafeInteger(identity.sequence) &&
    typeof identity.digest === "string" &&
    typeof frame.main === "string" &&
    typeof frame.overlays === "string" &&
    typeof frame.acknowledgment_proof === "string" &&
    (frame.next_refresh_at === undefined ||
      Number.isFinite(Date.parse(frame.next_refresh_at)));
}

// frameIsNewer orders a response against the frame on screen. Within one
// stream ID a higher sequence is newer. Across stream IDs no order exists,
// so a response is accepted only when it answers the latest request.
function frameIsNewer(current, candidate, latestGeneration) {
  if (current.streamId && current.streamId === candidate.streamId) {
    return candidate.sequence > current.sequence;
  }
  return candidate.generation === latestGeneration;
}

// applyFrame installs or adopts one response. It returns the outcome that
// completeRequest acts on.
function applyFrame(fetched, generation) {
  const {frame} = fetched;
  if (frame.protocol_version !== expectedProtocol ||
      frame.asset_version !== expectedAsset ||
      frame.markup_version !== expectedMarkup) {
    return {kind: "incompatible", assetVersion: frame.asset_version, markupVersion: frame.markup_version};
  }
  const candidate = {
    streamId: frame.frame.stream_id,
    sequence: frame.frame.sequence,
    generation,
  };
  if (!frameIsNewer(onScreen, candidate, requestGeneration)) {
    return {kind: "dropped"};
  }
  adoptClockSample(selectClockSample(fetched));
  const nextRefreshAt = frame.next_refresh_at === undefined
    ? undefined
    : Date.parse(frame.next_refresh_at);
  if (nextRefreshAt !== undefined && nextRefreshAt <= estimatedServerNow()) {
    return {kind: "expired"};
  }
  if (frame.frame.digest !== onScreen.digest) {
    try {
      installFrame(frame);
    } catch {
      return {kind: "renderer", assetVersion: frame.asset_version, markupVersion: frame.markup_version};
    }
  }
  onScreen = {
    streamId: frame.frame.stream_id,
    sequence: frame.frame.sequence,
    digest: frame.frame.digest,
    proof: frame.acknowledgment_proof,
    nextRefreshAt,
  };
  setFrameIdentity(document.querySelector("main"), frame);
  rendererFailures = 0;
  authenticationFailures = 0;
  recoveryAttempt = 0;
  skewAttempt = 0;
  updateFailing = false;
  if (streamConnected) {
    setConnection("connected", "Connected");
  }
  boundaryDelay = Math.min(
    boundaryDelayCapMilliseconds,
    Math.max(boundaryMarginMilliseconds, clockUncertaintyMilliseconds) +
      (Math.random() * boundaryJitterMilliseconds),
  );
  boundaryDeadline = nextRefreshAt;
  scheduleBoundary();
  clearTimeout(refreshTimer);
  refreshTimer = undefined;
  ensureRefresh();
  ensureEventStream(frame);
  void acknowledgeFrame(onScreen.proof, false);
  return {kind: "accepted"};
}

function selectClockSample(sample) {
  const offset = Math.round(
    sample.serverReference +
    (performance.now() - sample.monotonicReference) -
    Date.now(),
  );
  const {uncertainty} = sample;
  if (!clockSynchronized ||
      uncertainty <= maximumClockUncertaintyMilliseconds ||
      uncertainty < clockUncertaintyMilliseconds) {
    return {offset, uncertainty};
  }
  return {
    offset: Math.round(estimatedServerNow() - Date.now()),
    uncertainty: clockUncertaintyMilliseconds,
  };
}

// adoptClockSample moves the clock reference. The shown time never moves
// backward because of sample noise: a backward step up to
// clockHoldMilliseconds holds the shown time until real time catches up. A
// larger backward step is a real correction and applies at once.
function adoptClockSample(clock) {
  const shown = estimatedServerNow();
  clockReference = {
    serverMilliseconds: Date.now() + clock.offset,
    monotonicMilliseconds: performance.now(),
  };
  const corrected = rawServerNow();
  clockFloor = clockSynchronized && corrected < shown && shown - corrected <= clockHoldMilliseconds
    ? shown
    : -Infinity;
  clockOffsetMilliseconds = clock.offset;
  clockUncertaintyMilliseconds = clock.uncertainty;
  clockSynchronized = true;
  // A stale minute callback must not survive a correction.
  restartTicks();
  scheduleBoundary();
}

function rawServerNow() {
  return clockReference.serverMilliseconds +
    (performance.now() - clockReference.monotonicMilliseconds);
}

function estimatedServerNow() {
  return Math.max(rawServerNow(), clockFloor);
}

function scheduleRetry(delay) {
  clearTimeout(retryTimer);
  retryTimer = setTimeout(() => {
    retryTimer = undefined;
    void requestFrame();
  }, delay ?? recoveryBackoff());
}

function recoveryBackoff() {
  const base = Math.min(500 * (2 ** recoveryAttempt), maximumBackoffMilliseconds);
  recoveryAttempt++;
  return Math.round(base * (0.75 + (Math.random() * 0.5)));
}

function ensureRefresh() {
  if (refreshTimer !== undefined) {
    return;
  }
  refreshTimer = setTimeout(() => {
    refreshTimer = undefined;
    void requestFrame();
  }, frameRefreshMilliseconds);
}

// scheduleBoundary keeps one absolute deadline in server time, from the
// last accepted frame. Recovery never clears it, so the boundary request
// runs with or without the event stream. The timer is capped, and a timer
// that fires before the deadline arms the rest of the wait.
function scheduleBoundary() {
  clearTimeout(boundaryTimer);
  boundaryTimer = undefined;
  if (boundaryDeadline === undefined) {
    return;
  }
  const delay = Math.max(0, boundaryDeadline - estimatedServerNow() + boundaryDelay);
  boundaryTimer = setTimeout(() => {
    boundaryTimer = undefined;
    // A remainder below one millisecond is timer resolution, not a wait.
    if (boundaryDeadline - estimatedServerNow() + boundaryDelay >= 1) {
      scheduleBoundary();
      return;
    }
    boundaryDeadline = undefined;
    void requestFrame();
  }, Math.min(delay, maximumTimerDelayMilliseconds));
}

function ensureEventStream(frame) {
  if (eventSource && eventSourceStreamId === frame.stream_id) {
    return;
  }
  eventSource?.close();
  streamConnected = false;
  eventSourceStreamId = frame.stream_id;
  const query = new URLSearchParams({
    stream_id: frame.stream_id,
    after: String(frame.stream_position),
  });
  const source = new EventSource(`/display/events?${query}`);
  eventSource = source;
  source.addEventListener("open", () => {
    if (eventSource !== source) {
      return;
    }
    streamConnected = true;
    recoveryAttempt = 0;
    if (!updateFailing) {
      setConnection("connected", "Connected");
    }
  });
  source.addEventListener("invalidate", (event) => {
    if (eventSource !== source) {
      return;
    }
    let invalidation;
    try {
      invalidation = JSON.parse(event.data);
    } catch {
      void requestFrame();
      return;
    }
    if (invalidation.protocol_version !== expectedProtocol ||
        invalidation.asset_version !== expectedAsset ||
        invalidation.markup_version !== expectedMarkup) {
      void controlledReload(invalidation.asset_version, invalidation.markup_version);
      return;
    }
    void requestFrame();
  });
  source.addEventListener("error", () => {
    if (eventSource !== source) {
      return;
    }
    source.close();
    eventSource = undefined;
    eventSourceStreamId = "";
    streamConnected = false;
    if (!updateFailing) {
      setConnection("disconnected", "Connection lost. Reconnecting…");
    }
    // A complete frame comes before live updates again (ADR 0038).
    scheduleRetry();
  });
}

// controlledReload preflights the entry document with an abort, and
// reloads once per asset and markup pair. A preflight that fails or times
// out releases the reload and retries with backoff.
async function controlledReload(assetVersion, markupVersion) {
  if (reloadActive) {
    return;
  }
  reloadActive = true;
  setConnection("incompatible", "Updating Display…");
  const answersAtStart = maintenanceAnswers;
  const controller = new AbortController();
  const timeout = setTimeout(() => controller.abort(), requestTimeoutMilliseconds);
  try {
    const response = await fetch("/display", {
      credentials: "same-origin",
      cache: "no-store",
      headers: {"X-Beamers-Display-Preflight": "1"},
      signal: controller.signal,
    });
    if (maintenanceAnswer(response)) {
      enterMaintenance();
      releaseReload();
      return;
    }
    const availableAsset = response.headers.get("X-Beamers-Display-Asset");
    const availableMarkup = response.headers.get("X-Beamers-Display-Markup");
    if (response.ok && availableAsset && availableMarkup) {
      leaveMaintenance(answersAtStart);
    }
    // A maintenance answer that arrived after the preflight started keeps
    // the latch, and the frame on screen stays until maintenance ends.
    if (!response.ok || !availableAsset || !availableMarkup || maintenanceLatched ||
        (assetVersion && availableAsset !== assetVersion) ||
        (markupVersion && availableMarkup !== markupVersion)) {
      releaseReload();
      return;
    }
    const guardKey = `beamers-display-reload:${availableAsset}:${availableMarkup}`;
    const lastReload = Number(sessionStorage.getItem(guardKey) || "0");
    if (Date.now() - lastReload < reloadLoopWindowMilliseconds) {
      releaseReload();
      return;
    }
    sessionStorage.setItem(guardKey, String(Date.now()));
    window.location.reload();
  } catch {
    releaseReload();
  } finally {
    clearTimeout(timeout);
  }
}

function releaseReload() {
  reloadActive = false;
  setConnection("disconnected", "Connection lost. Reconnecting…");
  scheduleRetry();
}

// maintenanceAnswer reports a maintenance answer of any kind: upgrade,
// restore or shutdown.
function maintenanceAnswer(response) {
  return Boolean(response.headers.get("X-Beamers-Maintenance"));
}

function enterMaintenance() {
  maintenanceAnswers++;
  maintenanceLatched = true;
  setConnection("stale", staleMessage);
}

// leaveMaintenance clears the latch for an authoritative answer to a
// request that started when maintenanceAnswers was answersAtStart.
function leaveMaintenance(answersAtStart) {
  if (!maintenanceLatched || maintenanceAnswers !== answersAtStart) {
    return;
  }
  maintenanceLatched = false;
  setConnection("connecting", "Connecting…");
}

// parseFrame parses both parts of a frame into detached nodes. Template
// content is inert, and the content security policy forbids inline script.
function parseFrame(frame) {
  const mainContent = parseMarkup(frame.main);
  const mains = elementChildren(mainContent);
  if (mains.length !== 1 || mains[0].tagName.toLowerCase() !== "main" || hasText(mainContent)) {
    throw new RendererError("frame main markup is invalid");
  }
  const overlayContent = parseMarkup(frame.overlays);
  const overlays = elementChildren(overlayContent);
  if (hasText(overlayContent)) {
    throw new RendererError("frame overlay markup is invalid");
  }
  for (const overlay of overlays) {
    if (overlay.tagName.toLowerCase() !== "aside" ||
        !(overlay.hasAttribute("data-stage-message") || overlay.hasAttribute("data-urgent-notice"))) {
      throw new RendererError("frame overlay markup is invalid");
    }
  }
  return {main: mains[0], overlays};
}

function parseMarkup(markup) {
  const template = document.createElement("template");
  template.innerHTML = markup;
  return template.content;
}

function elementChildren(node) {
  return Array.from(node.children);
}

function hasText(node) {
  return Array.from(node.childNodes).some(
    (child) => child.nodeType === 3 && child.textContent.trim() !== "",
  );
}

// installFrame parses and binds a frame, then replaces main and the
// overlays in one synchronous block.
function installFrame(frame) {
  const parsed = parseFrame(frame);
  const nextBinding = bindFrame(parsed.main);
  const nextRotation = planRotation(nextBinding.rotations, rotationState);
  const outgoing = document.querySelector("main");
  if (!outgoing) {
    throw new RendererError("document has no main");
  }
  outgoing.replaceWith(parsed.main);
  for (const overlay of currentOverlays()) {
    overlay.remove();
  }
  parsed.main.after(...parsed.overlays);
  binding = nextBinding;
  rotationState = nextRotation;
  restartTicks();
}

function currentOverlays() {
  return [
    ...document.querySelectorAll("aside[data-stage-message]"),
    ...document.querySelectorAll("aside[data-urgent-notice]"),
  ];
}

function setFrameIdentity(main, frame) {
  if (!main) {
    return;
  }
  main.setAttribute("data-stream-id", frame.stream_id);
  main.setAttribute("data-stream-position", String(frame.stream_position));
  main.setAttribute("data-frame-sequence", String(frame.frame.sequence));
  main.setAttribute("data-frame-digest", frame.frame.digest);
}

// bindFrame checks every element of the binding contract and collects the
// elements that the tick timers update. A missing or invalid attribute is a
// renderer failure, never a silent install.
function bindFrame(main) {
  for (const row of bindingContract) {
    for (const element of selectAll(main, row.selector)) {
      for (const [name, grammar] of Object.entries(row.attributes)) {
        checkGrammar(grammar, element.getAttribute(name));
      }
    }
  }
  const result = {
    clocks: selectAll(main, "time[data-display-clock]").map((element) => ({
      element,
      formatter: clockFormatter(element.getAttribute("data-time-zone")),
    })),
    timers: [],
    notices: selectAll(main, "p[data-timer-adjustment-notice]").map((element) => ({
      element,
      expiresAt: Date.parse(element.getAttribute("data-expires-at")),
    })),
    progress: selectAll(main, "div.display-progress").map((element) => ({
      element,
      start: Date.parse(element.getAttribute("data-progress-start")),
      end: Date.parse(element.getAttribute("data-progress-end")),
    })),
    nowLines: selectAll(main, "li.display-timeline-now").map((element) => ({
      element,
      start: Date.parse(element.getAttribute("data-day-start")),
      end: Date.parse(element.getAttribute("data-day-end")),
    })),
    rotations: [],
  };
  for (const region of selectAll(main, "section[data-widget=stage-timer]")) {
    const clock = region.querySelector("time[data-stage-timer-clock]");
    if (!clock) {
      continue;
    }
    const direction = region.querySelector("p[data-timer-direction]");
    const label = region.querySelector("p[data-timer-emphasis-label]");
    if (!direction || !label) {
      throw new RendererError("Stage Timer markup is incomplete");
    }
    result.timers.push({
      region,
      clock,
      direction,
      label,
      countdown: clock.getAttribute("data-timer-mode") === "countdown",
      anchor: Date.parse(clock.getAttribute("data-timer-anchor")),
      thresholds: selectAll(region, "span[data-threshold-at]")
        .map((element) => ({
          at: Date.parse(element.getAttribute("data-threshold-at")),
          emphasis: element.getAttribute("data-threshold-emphasis"),
        }))
        .sort((first, second) => first.at - second.at),
    });
  }
  // A rotation Region is known by its position, so the client reads no
  // attribute that the binding contract does not name.
  for (const [index, region] of selectAll(main, "section[data-widget=rotation]").entries()) {
    result.rotations.push({
      name: `rotation-${index}`,
      seconds: Number(region.getAttribute("data-rotation-seconds")),
      pages: selectAll(region, "article[data-rotation-page]"),
    });
  }
  return result;
}

function selectAll(root, selector) {
  return Array.from(root.querySelectorAll(selector));
}

const bindTimePattern = /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\.\d{3}Z$/;

function checkGrammar(grammar, value) {
  if (value === null || value === undefined) {
    throw new RendererError("bind attribute is missing");
  }
  let valid;
  if (grammar === "time") {
    valid = bindTimePattern.test(value) && Number.isFinite(Date.parse(value));
  } else if (grammar === "zone") {
    valid = value !== "" && validTimeZone(value);
  } else if (grammar === "positive") {
    valid = /^[1-9][0-9]*$/.test(value);
  } else if (grammar === "key") {
    valid = /^[a-z0-9-]+$/.test(value);
  } else if (grammar.startsWith("enum:")) {
    valid = grammar.slice("enum:".length).split("|").includes(value);
  }
  if (!valid) {
    throw new RendererError("bind attribute is invalid");
  }
}

function validTimeZone(zone) {
  try {
    clockFormatter(zone);
    return true;
  } catch {
    return false;
  }
}

// planRotation chooses the visible page of each rotation Region. A page
// whose key is still present keeps its deadline, so a new frame does not
// restart the interval. A changed interval can only bring the deadline
// nearer. Exactly one page is visible when pages exist.
function planRotation(rotations, previous) {
  const now = performance.now();
  const planned = new Map();
  for (const rotation of rotations) {
    if (rotation.pages.length === 0) {
      continue;
    }
    const interval = rotation.seconds * 1000;
    const kept = previous.get(rotation.name);
    let active = kept ? rotation.pages.findIndex(
      (page) => page.getAttribute("data-rotation-key") === kept.key,
    ) : -1;
    let deadline;
    if (active >= 0) {
      deadline = kept.interval === interval
        ? kept.deadline
        : Math.min(kept.deadline, now + interval);
    } else {
      active = 0;
      deadline = now + interval;
    }
    for (const [index, page] of rotation.pages.entries()) {
      page.hidden = index !== active;
    }
    planned.set(rotation.name, {
      key: rotation.pages[active].getAttribute("data-rotation-key"),
      deadline,
      interval,
      pages: rotation.pages,
      active,
    });
  }
  return planned;
}

function scheduleTrackedUpdate(callback, delay) {
  const capped = Math.min(delay, maximumTimerDelayMilliseconds);
  let handle;
  handle = setTimeout(() => {
    updateTimers.delete(handle);
    if (capped < delay) {
      scheduleTrackedUpdate(callback, delay - capped);
      return;
    }
    callback();
  }, capped);
  updateTimers.add(handle);
  return handle;
}

function clearTrackedTimers() {
  for (const handle of updateTimers) {
    clearTimeout(handle);
  }
  updateTimers.clear();
}

// restartTicks paints every bound element now and schedules its updates
// from the current clock reference.
function restartTicks() {
  clearTrackedTimers();
  if (!binding) {
    return;
  }
  const current = binding;
  if (current.timers.length > 0 || current.notices.length > 0) {
    const fast = () => {
      const now = estimatedServerNow();
      for (const timer of current.timers) {
        paintStageTimer(timer, now);
      }
      for (const notice of current.notices) {
        notice.element.hidden = now >= notice.expiresAt;
      }
      scheduleTrackedUpdate(fast, 250);
    };
    fast();
  }
  if (current.progress.length > 0) {
    const paint = () => {
      const now = estimatedServerNow();
      for (const bar of current.progress) {
        paintProgress(bar, now);
      }
      scheduleTrackedUpdate(paint, 1000);
    };
    paint();
  }
  if (current.clocks.length > 0 || current.nowLines.length > 0) {
    const minute = () => {
      const now = estimatedServerNow();
      for (const clock of current.clocks) {
        const instant = new Date(now);
        clock.element.dateTime = instant.toISOString();
        clock.element.textContent = formatClockTime(clock.formatter, instant);
      }
      for (const line of current.nowLines) {
        const fraction = elapsedFraction(line.start, line.end, now);
        if (fraction !== null) {
          line.element.style.setProperty("--display-offset", String(Math.round(fraction * 10000)));
        }
      }
      scheduleTrackedUpdate(minute, minuteAlignmentDelay(estimatedServerNow()));
    };
    minute();
  }
  for (const rotation of rotationState.values()) {
    scheduleRotation(rotation);
  }
}

function scheduleRotation(rotation) {
  if (rotation.pages.length < 2) {
    return;
  }
  const advance = () => {
    rotation.pages[rotation.active].hidden = true;
    rotation.active = (rotation.active + 1) % rotation.pages.length;
    rotation.pages[rotation.active].hidden = false;
    rotation.key = rotation.pages[rotation.active].getAttribute("data-rotation-key");
    rotation.deadline = performance.now() + rotation.interval;
    scheduleTrackedUpdate(advance, rotation.interval);
  };
  scheduleTrackedUpdate(advance, Math.max(0, rotation.deadline - performance.now()));
}

// paintStageTimer writes the Stage Timer at one instant, with the rules of
// stagetimer.FrameAt: the emphasis of the most recently crossed threshold,
// and overtime only for a countdown.
function paintStageTimer(timer, now) {
  const remaining = timer.anchor - now;
  const overtime = timer.countdown && remaining < 0;
  let text;
  if (!timer.countdown) {
    text = formatTimerDuration(Math.max(now - timer.anchor, 0), false);
  } else if (overtime) {
    text = `+${formatTimerDuration(-remaining, false)}`;
  } else {
    text = formatTimerDuration(remaining, true);
  }
  let level = "normal";
  if (timer.countdown) {
    for (const threshold of timer.thresholds) {
      if (now >= threshold.at) {
        level = threshold.emphasis;
      }
    }
  }
  timer.clock.textContent = text;
  timer.direction.textContent = overtime ? "Overtime" : (timer.countdown ? "Remaining" : "Elapsed");
  timer.region.setAttribute("data-timer-emphasis", level);
  timer.region.setAttribute("data-timer-overtime", String(overtime));
  timer.label.textContent = level === "normal" ? "" : level[0].toUpperCase() + level.slice(1);
}

function paintProgress(bar, now) {
  const fraction = elapsedFraction(bar.start, bar.end, now);
  if (fraction === null) {
    bar.element.hidden = true;
    return;
  }
  bar.element.hidden = false;
  bar.element.style.setProperty("--display-progress", String(fraction));
  bar.element.setAttribute("aria-valuenow", String(Math.round(fraction * 100)));
}

// elapsedFraction is how far now sits between two instants, clamped to the span.
// It returns null for a span that cannot be measured, so a bar with unusable
// edges hides rather than sitting empty and implying no progress.
function elapsedFraction(start, end, now) {
  if (!Number.isFinite(start) || !Number.isFinite(end) || end <= start) {
    return null;
  }
  return Math.min(1, Math.max(0, (now - start) / (end - start)));
}

// minuteAlignmentDelay is how long until the next minute boundary of the
// estimated server clock. Scheduling from a fixed 60000ms interval instead
// would let the displayed minute sit up to 59s stale, since a paint that
// starts partway through a minute never catches back up to the boundary.
function minuteAlignmentDelay(now) {
  return 60000 - (now % 60000);
}

function formatTimerDuration(milliseconds, roundUp) {
  const seconds = roundUp
    ? Math.ceil(milliseconds / 1000)
    : Math.floor(milliseconds / 1000);
  return `${String(Math.floor(seconds / 60)).padStart(2, "0")}:` +
    String(seconds % 60).padStart(2, "0");
}

function clockFormatter(zone) {
  return new Intl.DateTimeFormat("en", {
    hour: "2-digit",
    minute: "2-digit",
    // h23 keeps midnight at 00 and noon at 12 without an AM or PM suffix.
    hourCycle: "h23",
    timeZone: zone,
  });
}

// formatClockTime renders a 24-hour wall clock, matching publictime.TimeLayout.
function formatClockTime(formatter, value) {
  const parts = {};
  for (const part of formatter.formatToParts(value)) {
    parts[part.type] = part.value;
  }
  return `${parts.hour}:${parts.minute}`;
}

// acknowledgeFrame sends one acknowledgment. While a POST is in flight, a
// later proof waits, and a newer proof replaces a waiting one. Applied-state
// reporting never replaces the frame on screen.
async function acknowledgeFrame(proof, rendererUnstable) {
  if (!proof) {
    return;
  }
  if (acknowledgmentInFlight) {
    acknowledgmentQueued = {proof, rendererUnstable};
    return;
  }
  acknowledgmentInFlight = true;
  try {
    await postAcknowledgment(proof, rendererUnstable);
  } finally {
    acknowledgmentInFlight = false;
  }
  const next = acknowledgmentQueued;
  acknowledgmentQueued = undefined;
  if (next) {
    await acknowledgeFrame(next.proof, next.rendererUnstable);
  }
}

// reportedClockMilliseconds saturates a clock offset at the limit that the
// server accepts, so the acknowledgment still records and Crew sees the
// excessive skew. The uncertainty needs no limit: it is half the round trip
// of a frame request, which aborts after requestTimeoutMilliseconds.
function reportedClockMilliseconds(value) {
  return Math.max(-maximumReportedClockMilliseconds,
    Math.min(maximumReportedClockMilliseconds, Math.round(value)));
}

async function postAcknowledgment(proof, rendererUnstable) {
  const controller = new AbortController();
  const timeout = setTimeout(() => controller.abort(), requestTimeoutMilliseconds);
  let response;
  try {
    response = await fetch(acknowledgmentPath, {
      method: "POST",
      credentials: "same-origin",
      headers: {"Content-Type": "application/json"},
      body: JSON.stringify({
        acknowledgment_proof: proof,
        clock_offset_milliseconds: reportedClockMilliseconds(clockOffsetMilliseconds),
        clock_uncertainty_milliseconds: Math.max(0, Math.round(clockUncertaintyMilliseconds)),
        renderer_unstable: rendererUnstable,
      }),
      signal: controller.signal,
    });
  } catch {
    return;
  } finally {
    clearTimeout(timeout);
  }
  // A maintenance answer is not a refusal. It sets Stale, and the periodic
  // refresh finds the end of the maintenance.
  if (maintenanceAnswer(response)) {
    enterMaintenance();
    return;
  }
  // The client never starts a request because of a refusal. A newer frame
  // arrives through the stream or the periodic refresh.
  if (response.ok) {
    acknowledgmentRefusals = 0;
    documentRoot.dataset.acknowledgment = "ok";
    return;
  }
  acknowledgmentRefusals++;
  if (acknowledgmentRefusals >= failureLimit) {
    documentRoot.dataset.acknowledgment = "failing";
  }
}

async function reportRendererFailure() {
  await acknowledgeFrame(onScreen.proof, true);
}

function setUpdateFailing() {
  updateFailing = true;
  setConnection("disconnected", "Display update failed. Retrying…");
}

// setConnection is the one place that changes the connection indicator.
// While the maintenance latch is set, every state shows Stale.
function setConnection(requestedState, requestedMessage) {
  const state = maintenanceLatched ? "stale" : requestedState;
  const message = maintenanceLatched ? staleMessage : requestedMessage;
  documentRoot.dataset.connection = state;
  const indicator = document.querySelector("#display-connection");
  if (indicator) {
    indicator.dataset.connection = state;
    indicator.textContent = message;
  }
}

// startDisplay binds the entry document at once, so its clock, timers and
// rotation run before the first frame. The entry document has no proof, so
// the client does not acknowledge it.
function startDisplay() {
  const serverTime = Date.parse(documentRoot.dataset.serverTime ?? "");
  if (Number.isFinite(serverTime)) {
    clockReference = {serverMilliseconds: serverTime, monotonicMilliseconds: performance.now()};
  }
  const main = document.querySelector("main");
  onScreen = {digest: main?.getAttribute("data-frame-digest") ?? ""};
  if (main) {
    try {
      const entryBinding = bindFrame(main);
      rotationState = planRotation(entryBinding.rotations, new Map());
      binding = entryBinding;
      restartTicks();
    } catch {
      // A binding failure is a renderer failure. The transport still runs,
      // and the first frame replaces the entry document.
      onScreen = {digest: ""};
    }
  }
  setConnection("connecting", "Connecting…");
  void requestFrame();
}

startDisplay();
