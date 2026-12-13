import assert from "node:assert/strict";
import fs from "node:fs";
import test from "node:test";
import vm from "node:vm";

// The fixtures pin the JSON that control.js reads and sends to the Go
// projection and decoders; program_json_test.go reads the same files.
const channelFixture = new URL("testdata/channel.json", import.meta.url);
const resultChannelFixture = new URL("testdata/result-channel.json", import.meta.url);
const commandsFixture = new URL("testdata/commands.json", import.meta.url);
const RELOAD_KEY = "beamers-program-reload";

function loadControl() {
  const context = {programControlTestHook: true, Uint8Array};
  vm.createContext(context);
  const source = fs.readFileSync(new URL("control.js", import.meta.url), "utf8");
  vm.runInContext(
    `${source}\nglobalThis.api = {createConsole, classifyAnswer, refKey, sameRef, retryDelay, streamDelay, mintCommandID, browserEnvironment};`,
    context,
  );
  context.api.context = context;
  return context.api;
}

const api = loadControl();

// The fake environment retains every request and stream. A console that
// loops passes a cap; the environment then stops answering, and the next
// flush fails the test with the count.
const MAX_REQUESTS = 500;
const MAX_STREAMS = 50;
let harnessOverflow = null;

class FakeElement {
  constructor(document) {
    this.document = document;
    this.dataset = {};
    this.attributes = {};
    this.children = [];
    this.ownText = "";
    this.listeners = {};
    this.hidden = false;
    this.disabled = false;
  }

  get textContent() {
    return this.ownText + this.children
      .map((child) => typeof child === "string" ? child : child.textContent)
      .join("");
  }

  set textContent(value) {
    this.ownText = String(value);
    this.children = [];
  }

  setAttribute(name, value) {
    this.attributes[name] = String(value);
  }

  getAttribute(name) {
    return this.attributes[name] ?? null;
  }

  addEventListener(type, listener) {
    (this.listeners[type] ??= []).push(listener);
  }

  // click ignores disabled, so a test proves that the console itself
  // refuses to send.
  click() {
    for (const listener of this.listeners.click ?? []) listener();
  }

  append(...nodes) {
    this.children.push(...nodes);
  }

  replaceChildren(...nodes) {
    this.ownText = "";
    this.children = [...nodes];
  }

  focus() {
    this.document.activeElement = this;
  }

  buttons() {
    return this.children.flatMap((child) => child instanceof FakeElement
      ? [...(child.listeners.click ? [child] : []), ...child.buttons()]
      : []);
  }
}

function fakeDocument() {
  const nodes = new Map();
  const document = {
    body: {dataset: {eventId: "1", sessionId: "2"}},
    hidden: false,
    activeElement: null,
    createTextNode: (text) => ({textContent: text}),
  };
  document.createElement = () => new FakeElement(document);
  document.controls = ["CLAIM", "REQUEST_HANDOVER", "HANDOVER", "TAKEOVER", "DISCONNECT"].map((action) => {
    const button = new FakeElement(document);
    button.dataset.controlAction = `CONTROL_ACTION_${action}`;
    return button;
  });
  document.results = ["Reveal", "ReplayReveal", "SkipToFinal", "SkipFromStage"].map((action) => {
    const button = new FakeElement(document);
    button.dataset.resultAction = action;
    return button;
  });
  document.querySelector = (selector) => {
    if (selector === 'meta[name="beamers-build"]') return {content: "build-a"};
    if (!nodes.has(selector)) nodes.set(selector, new FakeElement(document));
    return nodes.get(selector);
  };
  document.querySelectorAll = (selector) =>
    selector === "[data-control-action]"
      ? document.controls
      : selector === "[data-result-action]"
      ? document.results
      : [];
  document.querySelector("#connection-status").textContent = "Loading authoritative state…";
  return document;
}

function answer(status, body, build = "build-a") {
  const text = body === undefined ? "" : typeof body === "string" ? body : JSON.stringify(body);
  return {
    status,
    headers: {get: (name) => name === "X-Beamers-Build" ? build : null},
    text: async () => text,
    json: async () => JSON.parse(text),
  };
}

function channel(overrides = {}) {
  return {...JSON.parse(fs.readFileSync(channelFixture, "utf8")).channel, ...overrides};
}

// resultChannel is the Prizegiving fixture: a Taken Result on Program
// Output, and a Pending Result with the same title as Next and Preview.
function resultChannel(overrides = {}) {
  return {...JSON.parse(fs.readFileSync(resultChannelFixture, "utf8")).channel, ...overrides};
}

// withStatus returns the item with another Result status.
function withStatus(item, status) {
  return {...item, result: {...item.result, status}};
}

function refusal(status, code, message, members = {}) {
  return answer(status, {code, message, request_id: "R", ...members});
}

// fakeEnvironment answers reads with env.channel and commands with
// env.commandAnswers, in order. An answer can be a function that returns a
// promise, to hold an attempt in flight.
function fakeEnvironment() {
  let uuid = 0;
  const env = {
    document: fakeDocument(),
    channel: channel(),
    storage: new Map(),
    storageWrites: [],
    requests: [],
    commandAnswers: [],
    readAnswers: [],
    timers: [],
    reloads: 0,
    confirms: [],
    confirmAnswer: true,
    streams: [],
  };
  env.sessionStorage = {
    getItem: (key) => env.storage.has(key) ? env.storage.get(key) : null,
    setItem: (key, value) => {
      env.storageWrites.push(key);
      env.storage.set(key, String(value));
    },
  };
  env.fetch = async (url, init) => {
    if (env.requests.length >= MAX_REQUESTS) {
      harnessOverflow ??= `the console sent more than ${MAX_REQUESTS} requests`;
      return new Promise(() => {});
    }
    const request = {url, init};
    env.requests.push(request);
    const queue = init.method === "GET" ? env.readAnswers : env.commandAnswers;
    const next = queue.shift();
    if (typeof next === "function") return next(request);
    if (next instanceof Error) throw next;
    if (next !== undefined) return next;
    return init.method === "GET" ? answer(200, {channel: env.channel}) : answer(204);
  };
  env.setTimeout = (callback, delay) => {
    env.timers.push({callback, delay, cleared: false, fired: false});
    return env.timers.length;
  };
  env.clearTimeout = (id) => {
    env.timers[id - 1].cleared = true;
  };
  env.timeoutSignal = (delay) => ({timeout: delay});
  env.random = () => 0.5;
  env.crypto = {randomUUID: () => `uuid-${++uuid}`};
  env.confirm = (message) => {
    env.confirms.push(message);
    return env.confirmAnswer;
  };
  env.reload = () => {
    env.reloads++;
  };
  env.EventSource = class {
    constructor(url) {
      if (env.streams.length >= MAX_STREAMS) {
        harnessOverflow ??= `the console opened more than ${MAX_STREAMS} streams`;
        throw new Error("stream cap passed");
      }
      env.requestsBeforeStream ??= env.requests.length;
      this.url = url;
      this.listeners = {};
      this.readyState = 1;
      this.closed = false;
      this.account = env.channel.viewer_account_id;
      env.streams.push(this);
    }

    addEventListener(type, listener) {
      (this.listeners[type] ??= []).push(listener);
    }

    close() {
      this.readyState = 2;
      this.closed = true;
    }

    // emit sends an event. An invalidation names the Account of the
    // cookie when the stream connected, as the server does.
    emit(type, data = JSON.stringify({account_id: this.account})) {
      for (const listener of this.listeners[type] ?? []) listener({data});
    }
  };
  env.addVisibilityListener = (listener) => {
    env.visibility = listener;
  };
  env.addBeforeUnloadListener = () => {};
  env.posts = () => env.requests.filter((request) => request.init.method === "POST");
  env.reads = () => env.requests.filter((request) => request.init.method === "GET");
  env.node = (selector) => env.document.querySelector(selector);
  env.pendingText = () => env.node("#pending-commands").textContent;
  env.pendingButton = (label) =>
    env.node("#pending-commands").buttons().find((button) => button.textContent === label);
  env.due = () => env.timers.filter((timer) => !timer.cleared && !timer.fired);
  env.fire = (timer) => {
    timer.fired = true;
    timer.callback();
  };
  env.openStreams = () => env.streams.filter((stream) => !stream.closed);
  return env;
}

async function flush() {
  for (let index = 0; index < 20; index++) {
    await new Promise((resolve) => setImmediate(resolve));
  }
  if (harnessOverflow !== null) {
    const message = harnessOverflow;
    harnessOverflow = null;
    throw new Error(message);
  }
}

async function started(env = fakeEnvironment()) {
  const console = api.createConsole(env);
  await console.start();
  await flush();
  return {env, console};
}

function held() {
  let release;
  const promise = new Promise((resolve) => {
    release = resolve;
  });
  return {answer: () => promise, release};
}

async function click(button) {
  button.click();
  await flush();
}

test("attempt classification follows what each answer proves", () => {
  const form = (code, members = {}) => ({code, message: code, ...members});
  const cases = [
    [{thrown: true}, "uncertain"],
    [{status: 204, body: null}, "resolved"],
    [{status: 409, body: form("aborted", {recorded: true})}, "resolved"],
    [{status: 400, body: form("invalid_argument", {recorded: true})}, "resolved"],
    [{status: 403, body: form("permission_denied", {recorded: true})}, "resolved"],
    [{status: 409, body: form("control_generation_stale", {recorded: true})}, "resolved"],
    [{status: 400, body: form("invalid_argument")}, "refused"],
    [{status: 403, body: form("permission_denied")}, "refused"],
    [{status: 405, body: form("method_not_allowed")}, "refused"],
    [{status: 413, body: form("resource_exhausted")}, "refused"],
    [{status: 409, body: form("reload_required")}, "refused"],
    [{status: 409, body: form("account_mismatch")}, "account"],
    [{status: 401, body: form("unauthenticated")}, "uncertain"],
    [{status: 404, body: form("not_found")}, "uncertain"],
    [{status: 409, body: form("aborted")}, "uncertain"],
    [{status: 409, body: form("failed_precondition")}, "uncertain"],
    [{status: 409, body: form("control_generation_stale")}, "uncertain"],
    [{status: 500, body: form("internal")}, "uncertain"],
    [{status: 503, body: form("maintenance")}, "uncertain"],
    [{status: 503, body: form("unavailable")}, "uncertain"],
    [{status: 504, body: form("deadline_exceeded")}, "uncertain"],
    [{status: 502, body: null}, "uncertain"],
    [{status: 200, body: null}, "uncertain"],
    [{status: 400, body: {code: "invalid_argument"}}, "uncertain"],
    [{status: 400, body: ["invalid_argument"]}, "uncertain"],
    [{status: 200, body: form("ok")}, "uncertain"],
  ];
  for (const [input, want] of cases) {
    assert.equal(api.classifyAnswer(input).kind, want, JSON.stringify(input));
  }
  const recorded = api.classifyAnswer({
    status: 409, body: form("control_generation_stale", {recorded: true, replayed: false, generation_changed: true}),
  });
  assert.equal(recorded.replayed, false);
  assert.equal(recorded.generationChanged, true);
});

test("item references compare by every identity member", () => {
  const result = {
    kind: "Result",
    result: {kind: "EventAward", award_key: "best", display_order: 1},
  };
  assert.ok(api.sameRef(result, structuredClone(result)));
  assert.ok(!api.sameRef(result, {...result, result: {...result.result, award_key: "other"}}));
  assert.ok(!api.sameRef(result, {...result, result: {...result.result, display_order: 2}}));
  assert.ok(!api.sameRef({kind: "Entry", entry_id: 4}, {kind: "Entry", entry_id: 4, retry: true}));
  assert.ok(!api.sameRef({kind: "Entry", entry_id: 4}, {kind: "Entry", entry_id: 5}));
  assert.ok(!api.sameRef(undefined, undefined));
});

test("read retry backs off to ten seconds and stream recreation to thirty", () => {
  const reads = [0, 1, 2, 3, 4, 5].map((failures) => api.retryDelay(failures, () => 0.5));
  assert.equal(reads.join(","), "1000,2000,4000,8000,10000,10000");
  assert.equal(api.retryDelay(3, () => 1), 9600);
  assert.equal(api.retryDelay(4, () => 1), 10000);
  assert.equal(api.retryDelay(0, () => 0), 800);
  const streams = [0, 1, 2, 3, 4, 5, 6].map((failures) => api.streamDelay(failures, () => 0.5));
  assert.equal(streams.join(","), "1000,2000,4000,8000,16000,30000,30000");
  assert.equal(api.streamDelay(4, () => 1), 19200);
  assert.equal(api.streamDelay(5, () => 1), 30000);
});

test("command IDs fall back to random bytes outside a secure context", () => {
  let fill = 0;
  const crypto = {
    getRandomValues(bytes) {
      fill++;
      for (let index = 0; index < bytes.length; index++) bytes[index] = (index * 17 + fill) % 256;
      return bytes;
    },
  };
  const first = api.mintCommandID(crypto);
  const second = api.mintCommandID(crypto);
  assert.match(first, /^[0-9a-f]{32}$/);
  assert.match(second, /^[0-9a-f]{32}$/);
  assert.notEqual(first, second);
  assert.equal(api.mintCommandID({randomUUID: () => "uuid"}), "uuid");
});

test("the console sends the bodies that the Go decoders accept", async () => {
  const {env, console} = await started();
  await click(env.document.controls[0]);
  const beacon = env.node("#program-items").buttons().find((button) => button.textContent === "Beacon");
  await click(beacon);
  await click(env.node("#take"));
  await click(env.node("#defer"));
  env.channel = resultChannel();
  await console.read();
  await click(env.document.controls[4]);
  await click(env.document.results[0]);
  await click(env.document.results[3]);
  const sent = env.posts().map((request) => ({
    route: request.url.replace("/crew/program/2/", ""),
    body: request.init.body,
  }));
  for (const request of env.posts()) {
    assert.equal(request.init.headers["Content-Type"], "application/json");
    assert.equal(request.init.headers["X-Beamers-Build"], "build-a");
    assert.equal(request.init.signal.timeout, 15000);
    assert.equal(JSON.parse(request.init.body).expected_account_id, 1);
  }
  for (const request of env.reads()) {
    assert.equal(request.init.headers["X-Beamers-Build"], "build-a");
    assert.equal(request.url, "/crew/program/2/channel?event_id=1");
  }
  if (process.env.UPDATE_CONSOLE_FIXTURES) {
    fs.writeFileSync(commandsFixture, `${JSON.stringify(sent, null, 2)}\n`);
  }
  assert.equal(JSON.stringify(sent), JSON.stringify(JSON.parse(fs.readFileSync(commandsFixture, "utf8"))));
});

test("the page keeps the DOM values of the browser certification", async () => {
  const {env} = await started();
  const output = env.node('[data-item="programOutput"]');
  assert.equal(output.textContent, "Final starting");
  assert.equal(output.dataset.kind, "PROGRAM_ITEM_KIND_STARTING");
  assert.equal(output.dataset.entryId, "");
  assert.equal(output.dataset.revision, "7");
  assert.equal(env.node('[data-item="preview"]').textContent, "Aurora");
  assert.match(env.node("#connection-status").textContent, /revision 7/);
  assert.equal(env.node("#owner").textContent, "Ada Admin · connected");
  const buttons = env.node("#program-items").buttons();
  assert.equal(
    buttons.map((button) => `${button.textContent}=${button.getAttribute("aria-pressed")}`).join(","),
    "Final upcoming=false,Final starting=false,Aurora=true,Beacon=false,Final ending=false,Standby=false",
  );
  assert.equal(buttons[1].getAttribute("aria-label"), "Preview Final starting");
  assert.equal(env.node("#defer").hidden, false);
  assert.equal(env.document.controls[0].dataset.controlAction, "CONTROL_ACTION_CLAIM");
  env.channel = channel({program_output: {ref: {kind: "Entry", entry_id: 4}, title: "Aurora"}});
  env.streams[0].emit("invalidate");
  await flush();
  assert.equal(output.dataset.kind, "PROGRAM_ITEM_KIND_ENTRY");
  assert.equal(output.dataset.entryId, "4");
});

// A stream belongs to the Account of its epoch, so it opens only when the
// first read names that Account.
test("the stream opens when the first read names the Account", async () => {
  const env = fakeEnvironment();
  const read = held();
  env.readAnswers.push(read.answer);
  const console = api.createConsole(env);
  const starting = console.start();
  assert.equal(env.streams.length, 0);
  assert.equal(env.node("#connection-status").textContent, "Loading authoritative state…");
  read.release(answer(200, {channel: env.channel}));
  await starting;
  assert.equal(env.streams.length, 1);
  assert.equal(env.streams[0].url, "/crew/program/2/events?event_id=1");
  assert.equal(env.requestsBeforeStream, 1);
  assert.match(env.node("#connection-status").textContent, /^Live revision 7/);
});

test("a page that starts in the upgrade shell retries the read and then opens its stream", async () => {
  const env = fakeEnvironment();
  env.readAnswers.push(refusal(503, "maintenance", "upgrade in progress"));
  await started(env);
  assert.equal(env.openStreams().length, 0);
  assert.equal(env.due().map((timer) => timer.delay).join(","), "1000");
  await click(env.node("#take"));
  await click(env.document.controls[0]);
  await click(env.document.controls[4]);
  for (const button of env.document.results) await click(button);
  assert.equal(env.posts().length, 0);
  assert.equal(env.node("#connection-status").textContent, "Loading authoritative state…");
  env.fire(env.due()[0]);
  await flush();
  assert.match(env.node("#connection-status").textContent, /^Live revision 7/);
  assert.equal(env.openStreams().length, 1);
});

test("an uncertain attempt keeps the exact command until an answer proves it", async () => {
  const {env} = await started();
  env.commandAnswers.push(new Error("connection reset"));
  await click(env.node("#take"));
  assert.match(env.pendingText(), /Take: no answer yet/);
  assert.equal(env.node("#take").textContent, "Retry exact Take");
  // The channel moves on; the retry sends the stored bytes and no read
  // comes first.
  env.channel = channel({live_state_revision: 9});
  const before = env.requests.length;
  await click(env.node("#take"));
  assert.equal(env.requests[before].init.method, "POST");
  const [first, second] = env.posts();
  assert.equal(second.init.body, first.init.body);
  assert.equal(env.pendingText(), "");
});

test("the Pending commands region retries the stored bytes", async () => {
  const {env} = await started();
  env.commandAnswers.push(new Error("timeout"));
  await click(env.node("#take"));
  await click(env.pendingButton("Retry exact Take"));
  const [first, second] = env.posts();
  assert.equal(second.init.body, first.init.body);
  assert.equal(env.pendingText(), "");
});

test("a refusal before any uncertain attempt releases the command", async () => {
  const {env} = await started();
  env.commandAnswers.push(refusal(400, "invalid_argument", "Bad request"));
  await click(env.node("#take"));
  assert.equal(env.pendingText(), "");
  assert.match(env.node("#program-notice").textContent, /Bad request/);
  await click(env.node("#take"));
  const [first, second] = env.posts();
  assert.notEqual(JSON.parse(second.init.body).command_id, JSON.parse(first.init.body).command_id);
});

test("a recorded refusal resolves the command", async () => {
  const {env} = await started();
  env.commandAnswers.push(refusal(409, "aborted", "Stale", {recorded: true, replayed: false, generation_changed: false}));
  await click(env.node("#take"));
  assert.equal(env.pendingText(), "");
  assert.match(env.node("#program-notice").textContent, /Stale/);
});

test("a refusal after an uncertain attempt leaves the outcome unknown", async () => {
  const {env} = await started();
  env.commandAnswers.push(new Error("timeout"), refusal(403, "permission_denied", "Not permitted"));
  await click(env.node("#take"));
  await click(env.node("#take"));
  assert.match(env.pendingText(), /Take: outcome unknown: check Program Output \(Not permitted\)/);
  assert.ok(env.pendingButton("Retry exact Take"));
  assert.ok(env.pendingButton("Dismiss"));
});

test("a refusal of another generation after uncertainty leaves the outcome unknown", async () => {
  for (const [code, replayed] of [
    ["control_generation_stale", false],
    ["permission_denied", false],
    ["control_generation_stale", true],
  ]) {
    const name = `${code} replayed=${replayed}`;
    const {env} = await started();
    env.commandAnswers.push(
      new Error("timeout"),
      refusal(409, code, "Refused", {recorded: true, replayed, generation_changed: true}),
    );
    await click(env.node("#take"));
    await click(env.node("#take"));
    assert.match(env.pendingText(), /Take: outcome unknown/, name);
    assert.equal(env.pendingButton("Retry exact Take"), undefined, name);
    assert.ok(env.pendingButton("Dismiss"), name);
    await click(env.node("#take"));
    assert.equal(env.posts().length, 2, name);
  }
  {
    const {env} = await started();
    env.commandAnswers.push(
      new Error("timeout"),
      refusal(409, "control_generation_stale", "Refused", {
        recorded: true, replayed: false, generation_changed: false,
      }),
    );
    await click(env.node("#take"));
    await click(env.node("#take"));
    assert.equal(env.pendingText(), "");
  }
  const {env} = await started();
  env.commandAnswers.push(refusal(409, "control_generation_stale", "Refused", {
    recorded: true, replayed: false, generation_changed: true,
  }));
  await click(env.node("#take"));
  assert.equal(env.pendingText(), "");
  assert.match(env.node("#program-notice").textContent, /Refused/);
});

// A Take commits in generation G1 and its answer is lost. A Restore makes
// G2 and removes the Take with its receipt. The first retry records a
// stale-generation refusal in G2, and its answer is lost too. The second
// retry gets that receipt replayed, which proves nothing about the Take.
test("a replayed refusal after a Restore and two lost answers leaves the outcome unknown", async () => {
  const {env} = await started();
  env.commandAnswers.push(
    new Error("answer lost"),
    new Error("answer lost"),
    refusal(409, "control_generation_stale", "Program control changed", {
      recorded: true, replayed: true, generation_changed: true,
    }),
  );
  await click(env.node("#take"));
  env.channel = channel({control_generation: "g2"});
  await click(env.node("#take"));
  await click(env.node("#take"));
  assert.equal(env.posts().length, 3);
  const bodies = new Set(env.posts().map((request) => request.init.body));
  assert.equal(bodies.size, 1);
  assert.match(env.pendingText(), /^Take: outcome unknown: check Program Output \(Program control changed\)/);
  assert.equal(env.pendingButton("Retry exact Take"), undefined);
  assert.ok(env.pendingButton("Dismiss"));
  assert.equal(env.node("#take").textContent, "Retry exact Take");
});

test("a build change on a command reloads once and keeps an uncertain entry", async () => {
  const {env} = await started();
  env.commandAnswers.push(refusal(409, "reload_required", "Reload"));
  await click(env.node("#take"));
  assert.equal(env.reloads, 1);
  assert.equal(env.pendingText(), "");

  const uncertain = fakeEnvironment();
  uncertain.storage = env.storage;
  await started(uncertain);
  uncertain.commandAnswers.push(new Error("timeout"), refusal(409, "reload_required", "Reload"));
  await click(uncertain.node("#take"));
  await click(uncertain.node("#take"));
  assert.match(uncertain.pendingText(), /Take: outcome unknown/);
  assert.equal(uncertain.pendingButton("Retry exact Take"), undefined);
  // The flag of the first page stops a second reload under the same builds.
  assert.equal(uncertain.reloads, 0);
  assert.match(uncertain.node("#program-notice").textContent, /Reload required/);
});

test("a build change on a read reloads once", async () => {
  const env = fakeEnvironment();
  env.readAnswers.push(answer(409, {code: "reload_required", message: "Reload"}, "build-b"));
  await started(env);
  assert.equal(env.reloads, 1);
  const again = fakeEnvironment();
  again.storage = env.storage;
  again.readAnswers.push(answer(409, {code: "reload_required", message: "Reload"}, "build-b"));
  await started(again);
  assert.equal(again.reloads, 0);
  assert.match(again.node("#program-notice").textContent, /Reload required/);
});

// A browser that denies storage throws when a script reads
// window.sessionStorage.
test("a browser that denies storage starts the console and does not reload", async () => {
  const {context} = api;
  context.window = {
    get sessionStorage() {
      throw new Error("storage denied");
    },
  };
  context.document = {};
  let browser;
  try {
    browser = api.browserEnvironment();
  } finally {
    delete context.window;
    delete context.document;
  }
  const env = fakeEnvironment();
  env.sessionStorage = browser.sessionStorage;
  env.readAnswers.push(answer(409, {code: "reload_required", message: "Reload"}, "build-b"));
  await started(env);
  assert.equal(env.reloads, 0);
  assert.match(env.node("#program-notice").textContent, /Reload required/);
});

test("pending commands live in the memory of the page only", async () => {
  const {env} = await started();
  env.commandAnswers.push(new Error("offline"), refusal(409, "reload_required", "Reload"));
  await click(env.node("#take"));
  await click(env.document.controls[0]);
  assert.match(env.pendingText(), /Take: no answer yet/);
  await click(env.pendingButton("Dismiss"));
  assert.equal(env.pendingText(), "");
  assert.equal(env.storageWrites.join(","), RELOAD_KEY);
  const reloaded = fakeEnvironment();
  reloaded.storage = env.storage;
  await started(reloaded);
  assert.equal(reloaded.pendingText(), "");
  assert.equal(reloaded.node("#take").textContent, "Take Preview");
});

test("one attempt per command is in flight", async () => {
  const {env} = await started();
  const attempt = held();
  env.commandAnswers.push(attempt.answer);
  env.node("#take").click();
  env.node("#take").click();
  await flush();
  assert.equal(env.posts().length, 1);
  assert.equal(env.node("#take").disabled, true);
  attempt.release(answer(204));
  await flush();
  assert.equal(env.node("#take").disabled, false);
});

test("a late answer of an older command changes nothing", async () => {
  const {env, console} = await started();
  const late = held();
  env.commandAnswers.push(new Error("offline"), late.answer, new Error("offline"));
  await click(env.node("#take"));
  const first = [...console.state.pending.values()][0];
  console.attempt(first);
  await flush();
  // The first command is resolved elsewhere; the operator makes a new one.
  console.state.pending.clear();
  await click(env.node("#take"));
  const second = [...console.state.pending.values()][0];
  assert.notEqual(second.commandId, first.commandId);
  const readsBefore = env.reads().length;
  late.release(answer(204));
  await flush();
  assert.ok([...console.state.pending.values()][0] === second);
  assert.match(env.pendingText(), /Take: no answer yet/);
  assert.equal(env.node("#take").textContent, "Retry exact Take");
  assert.equal(env.reads().length, readsBefore + 1);
});

test("an Account mismatch suspends the page until a read of the new Account", async () => {
  const {env} = await started();
  env.commandAnswers.push(new Error("timeout"));
  await click(env.node("#take"));
  const staleRetry = env.pendingButton("Retry exact Take");
  const outstanding = held();
  env.readAnswers.push(outstanding.answer);
  env.streams[0].emit("invalidate");
  await flush();
  const readsBefore = env.reads().length;
  const forbidden = refusal(403, "permission_denied", "Program control not permitted");
  env.commandAnswers.push(refusal(409, "account_mismatch", "Another Account is signed in; reload the page."));
  env.readAnswers.push(forbidden);
  await click(env.node("#take"));
  // The advance of the epoch sends one read that supersedes the
  // outstanding one, and the command sends none.
  assert.equal(env.reads().length, readsBefore + 1);
  assert.equal(env.node("#pending-region").hidden, true);
  assert.equal(env.pendingText(), "");
  assert.equal(env.node("#take").disabled, true);
  assert.ok(env.document.controls.every((button) => button.disabled));
  assert.ok(env.node("#program-items").buttons().every((button) => button.disabled));
  assert.equal(env.openStreams().length, 0);
  assert.match(env.node("#program-notice").textContent, /Program control not permitted/);
  // A read sent before the mismatch is never adopted.
  outstanding.release(answer(200, {channel: channel({live_state_revision: 8})}));
  await flush();
  assert.match(env.node("#program-notice").textContent, /Program control not permitted/);
  assert.equal(env.node("#pending-region").hidden, true);
  assert.equal(env.node('[data-item="programOutput"]').dataset.revision, "7");
  const posts = env.posts().length;
  await click(env.node("#take"));
  await click(env.document.controls[0]);
  await click(env.node("#program-items").buttons()[0]);
  assert.equal(env.posts().length, posts);

  env.channel = channel({viewer_account_id: 2});
  env.fire(env.due().find((timer) => timer.delay === 1000));
  await flush();
  assert.equal(env.node("#pending-region").hidden, false);
  assert.equal(env.pendingText(), "");
  assert.equal(env.node("#take").disabled, false);
  assert.equal(env.node("#take").textContent, "Take Preview");
  assert.equal(env.openStreams().length, 1);
  assert.equal(env.streams.length, 2);
  // A button of the entry of Account 1 sends nothing for Account 2.
  await click(staleRetry);
  assert.equal(env.posts().length, posts);
  await click(env.node("#take"));
  const sent = JSON.parse(env.posts().at(-1).init.body);
  assert.equal(sent.expected_account_id, 2);
  assert.notEqual(sent.command_id, JSON.parse(env.posts()[0].init.body).command_id);
});

test("an unauthenticated answer suspends the page and asks for a sign-in", async () => {
  const {env} = await started();
  env.commandAnswers.push(new Error("timeout"), refusal(401, "unauthenticated", "Sign in"));
  await click(env.node("#take"));
  const staleRetry = env.pendingButton("Retry exact Take");
  const recovery = held();
  env.readAnswers.push(recovery.answer);
  await click(env.document.controls[0]);
  assert.equal(env.node("#pending-region").hidden, true);
  assert.equal(env.openStreams().length, 0);
  assert.match(env.node("#program-notice").textContent, /Sign in again/);
  // No click sends or makes a command while the page is suspended.
  const posts = env.posts().length;
  await click(staleRetry);
  await click(env.node("#program-items").buttons()[0]);
  await click(env.document.controls[3]);
  assert.equal(env.posts().length, posts);
  assert.equal(env.confirms.length, 0);
  recovery.release(answer(200, {channel: env.channel}));
  await flush();
  assert.equal(env.node("#pending-region").hidden, false);
  assert.match(env.pendingText(), /^Take: no answer yet.*Claim: no answer yet/);
  assert.doesNotMatch(env.pendingText(), /Preview/);
  assert.equal(env.openStreams().length, 1);
});

test("a read without a signed-in Account suspends the page", async () => {
  const env = fakeEnvironment();
  env.readAnswers.push(refusal(401, "unauthenticated", "Sign in"), refusal(401, "unauthenticated", "Sign in"));
  await started(env);
  assert.equal(env.openStreams().length, 0);
  assert.ok(env.node("#program-notice").children.some((child) => child.href === "/sign-in"));
  // A refusal of a suspended page waits for the retry delay, so it backs
  // off and cannot loop.
  assert.equal(env.reads().length, 1);
  assert.equal(env.due().map((timer) => timer.delay).join(","), "1000");
  env.fire(env.due()[0]);
  await flush();
  assert.equal(env.reads().length, 2);
  assert.equal(env.openStreams().length, 0);
  assert.equal(env.due().map((timer) => timer.delay).join(","), "2000");
  env.fire(env.due()[0]);
  await flush();
  assert.equal(env.openStreams().length, 1);
  assert.match(env.node("#connection-status").textContent, /^Live revision 7/);
});

// Account 1 has an uncertain Take. Another tab signs in as Account 2, and
// the next read succeeds without an Account mismatch first.
test("a read of another Account replaces the stream and hides earlier commands", async () => {
  const {env} = await started();
  env.commandAnswers.push(new Error("timeout"));
  await click(env.node("#take"));
  const staleRetry = env.pendingButton("Retry exact Take");
  const posts = env.posts().length;
  env.channel = channel({viewer_account_id: 2});
  env.streams[0].emit("invalidate");
  await flush();
  assert.equal(env.streams.length, 2);
  assert.equal(env.streams[0].closed, true);
  assert.equal(env.openStreams().length, 1);
  assert.equal(env.openStreams()[0], env.streams[1]);
  assert.equal(env.pendingText(), "");
  assert.equal(env.node("#take").textContent, "Take Preview");
  // The closed stream of Account 1 triggers nothing.
  const reads = env.reads().length;
  env.streams[0].emit("invalidate");
  env.streams[0].readyState = 2;
  env.streams[0].emit("error");
  await flush();
  assert.equal(env.reads().length, reads);
  assert.equal(env.due().length, 0);
  assert.equal(env.streams.length, 2);
  await click(staleRetry);
  assert.equal(env.posts().length, posts);
  await click(env.node("#take"));
  assert.equal(env.posts().length, posts + 1);
  const sent = JSON.parse(env.posts().at(-1).init.body);
  assert.equal(sent.expected_account_id, 2);
  assert.notEqual(sent.command_id, JSON.parse(env.posts()[0].init.body).command_id);
  // A later read of the same Account keeps the stream.
  env.streams[1].emit("invalidate");
  await flush();
  assert.equal(env.streams.length, 2);
  // Account 1 signs in again: its entry shows again and Account 2's hides.
  env.channel = channel({viewer_account_id: 1});
  env.streams[1].emit("invalidate");
  await flush();
  assert.equal(env.streams.length, 3);
  assert.equal(env.openStreams().length, 1);
  assert.match(env.pendingText(), /^Take: no answer yet/);
});

// Account 1 has an uncertain Take. Another tab signs in as an Account that
// may not read the channel, and the next read is refused.
test("a refused channel read suspends the page until an authorized read", async () => {
  for (const [status, code] of [[403, "permission_denied"], [404, "not_found"]]) {
    const {env} = await started();
    env.commandAnswers.push(new Error("timeout"));
    await click(env.node("#take"));
    const staleRetry = env.pendingButton("Retry exact Take");
    env.readAnswers.push(refusal(status, code, "Program control not permitted"));
    env.readAnswers.push(refusal(status, code, "Program control not permitted"));
    env.visibility();
    await flush();
    assert.equal(env.node("#pending-region").hidden, true, code);
    assert.equal(env.pendingText(), "", code);
    assert.equal(env.node("#take").disabled, true, code);
    assert.ok(env.document.controls.every((button) => button.disabled), code);
    assert.equal(env.openStreams().length, 0, code);
    assert.match(env.node("#program-notice").textContent, /Program control not permitted/, code);
    const posts = env.posts().length;
    await click(staleRetry);
    await click(env.node("#take"));
    await click(env.document.controls[0]);
    await click(env.node("#program-items").buttons()[0]);
    assert.equal(env.posts().length, posts, code);

    env.fire(env.due().find((timer) => timer.delay === 1000));
    await flush();
    assert.equal(env.node("#pending-region").hidden, false, code);
    assert.match(env.pendingText(), /^Take: no answer yet/, code);
    assert.equal(env.openStreams().length, 1, code);
    await click(staleRetry);
    assert.equal(env.posts().length, posts + 1, code);
  }
});

// assertSuspended checks that a console shows and sends nothing for any
// Account.
function assertSuspended(env, name) {
  assert.equal(env.node("#pending-region").hidden, true, name);
  assert.equal(env.pendingText(), "", name);
  assert.equal(env.openStreams().length, 0, name);
  assert.equal(env.node("#take").disabled, true, name);
  assert.ok(env.document.controls.every((button) => button.disabled), name);
}

// Schedule of the review: Account 1 has an uncertain Take, and the console
// is suspended. Account 1 signs in again, and its recovery read is slow.
// Account 2, without Event access, signs in, and a newer read is refused.
// The late recovery read of Account 1 must not resume the console.
test("a refusal while suspended drops the recovery read of the earlier Account", async () => {
  const {env} = await started();
  env.commandAnswers.push(new Error("timeout"));
  await click(env.node("#take"));
  const staleRetry = env.pendingButton("Retry exact Take");
  const recovery = held();
  env.readAnswers.push(recovery.answer);
  env.commandAnswers.push(refusal(409, "account_mismatch", "Another Account is signed in; reload the page."));
  await click(env.node("#take"));
  assertSuspended(env, "after the mismatch");
  const posts = env.posts().length;
  env.readAnswers.push(refusal(403, "permission_denied", "Program control not permitted"));
  env.visibility();
  await flush();
  recovery.release(answer(200, {channel: env.channel}));
  await flush();
  assertSuspended(env, "after the late recovery read");
  await click(staleRetry);
  await click(env.node("#take"));
  assert.equal(env.posts().length, posts);
  // The suspended page keeps reading with a backoff, and resumes only on a
  // read that it starts after the refusal.
  env.readAnswers.push(refusal(403, "permission_denied", "Program control not permitted"));
  env.fire(env.due().find((timer) => timer.delay === 1000));
  await flush();
  assertSuspended(env, "after a second refusal");
  env.fire(env.due().find((timer) => timer.delay === 2000));
  await flush();
  assert.equal(env.openStreams().length, 1);
  assert.match(env.pendingText(), /^Take: no answer yet/);
});

// Schedule of the review: the first read of Account 1 is slow, and Account
// 2 signs in. A newer read names Account 2. No stream opens before a read
// names its Account, so no stream of Account 1 can stay open.
test("a page whose first read is slow opens one stream, for the Account of the read that wins", async () => {
  const env = fakeEnvironment();
  const first = held();
  env.readAnswers.push(first.answer);
  const console = api.createConsole(env);
  const starting = console.start();
  assert.equal(env.streams.length, 0);
  env.channel = channel({viewer_account_id: 2});
  env.visibility();
  await flush();
  assert.equal(env.openStreams().length, 1);
  const stream = env.openStreams()[0];
  first.release(answer(200, {channel: channel({viewer_account_id: 1})}));
  await starting;
  await flush();
  assert.equal(env.streams.length, 1);
  assert.ok(env.openStreams()[0] === stream);
  await click(env.node("#take"));
  assert.equal(JSON.parse(env.posts().at(-1).init.body).expected_account_id, 2);
});

// Every event that can mean another Account starts a new epoch. A read of
// the earlier epoch that arrives late never resumes the console.
test("a delayed read of an earlier epoch never resumes the console", async () => {
  const refusals = {
    "read unauthenticated": {read: () => refusal(401, "unauthenticated", "Sign in")},
    "read permission_denied": {read: () => refusal(403, "permission_denied", "Not permitted")},
    "read not_found": {read: () => refusal(404, "not_found", "not found")},
    "command account_mismatch": {command: () => refusal(409, "account_mismatch", "Another Account")},
    "command unauthenticated": {command: () => refusal(401, "unauthenticated", "Sign in")},
  };
  for (const [name, trigger] of Object.entries(refusals)) {
    const {env, console} = await started();
    env.commandAnswers.push(new Error("timeout"));
    await click(env.node("#take"));
    const staleRetry = env.pendingButton("Retry exact Take");
    const late = held();
    env.readAnswers.push(late.answer);
    env.streams.at(-1).emit("invalidate");
    await flush();
    const refused = () => refusal(403, "permission_denied", "Not permitted");
    if (trigger.read) {
      // A read that supersedes the late one, as the start of the console
      // sends.
      env.readAnswers.push(trigger.read(), refused());
      console.read();
    } else {
      env.commandAnswers.push(trigger.command());
      env.readAnswers.push(refused(), refused());
      await click(env.node("#take"));
    }
    await flush();
    assertSuspended(env, name);
    const posts = env.posts().length;
    late.release(answer(200, {channel: env.channel}));
    await flush();
    assertSuspended(env, `${name}: after the late read`);
    await click(staleRetry);
    assert.equal(env.posts().length, posts, name);
  }
});

// A resume also starts an epoch, so a read of the suspended epoch that
// answers after the resume changes nothing.
test("a refusal of a read of the suspended epoch after the resume changes nothing", async () => {
  const {env} = await started();
  const older = held();
  const newer = held();
  env.commandAnswers.push(refusal(409, "account_mismatch", "Another Account"));
  env.readAnswers.push(older.answer, newer.answer);
  await click(env.node("#take"));
  env.visibility();
  await flush();
  assert.equal(env.reads().length, 3);
  newer.release(answer(200, {channel: env.channel}));
  await flush();
  assert.equal(env.openStreams().length, 1);
  const stream = env.openStreams()[0];
  older.release(refusal(403, "permission_denied", "Not permitted"));
  await flush();
  assert.equal(env.openStreams()[0], stream);
  assert.equal(env.node("#take").disabled, false);
  assert.equal(env.reads().length, 3);
});

// Review schedule, both orders: Account 1 has an uncertain Take and the
// page is suspended. The recovery read of Account 1 is slow. Account 2,
// without Event access, signs in, and a newer read is refused. Only the
// newest read applies, so the page stays suspended in both orders and a
// later read resumes it.
test("only the newest recovery read can resume a suspended page", async () => {
  for (const order of ["refusal first", "recovery first"]) {
    const {env} = await started();
    env.commandAnswers.push(new Error("timeout"));
    await click(env.node("#take"));
    const staleRetry = env.pendingButton("Retry exact Take");
    const recovery = held();
    const refused = held();
    env.readAnswers.push(recovery.answer, refused.answer);
    env.commandAnswers.push(refusal(409, "account_mismatch", "Another Account"));
    await click(env.node("#take"));
    env.visibility();
    await flush();
    const posts = env.posts().length;
    const deliveries = [
      () => recovery.release(answer(200, {channel: env.channel})),
      () => refused.release(refusal(403, "permission_denied", "Not permitted")),
    ];
    if (order === "refusal first") deliveries.reverse();
    for (const deliver of deliveries) {
      deliver();
      await flush();
      assertSuspended(env, order);
      await click(staleRetry);
      await click(env.node("#take"));
    }
    assert.equal(env.posts().length, posts, order);
    // The refusal of the newest read scheduled the next read.
    assert.equal(env.due().map((timer) => timer.delay).join(","), "1000", order);
    env.fire(env.due()[0]);
    await flush();
    assert.equal(env.openStreams().length, 1, order);
    assert.match(env.pendingText(), /^Take: no answer yet/, order);
    assert.equal(env.posts().length, posts, order);
  }
});

// Review schedule, both directions: a command answer of an earlier epoch
// settles its own entry and leaves the notice of the current Account.
test("a command answer of an earlier epoch never changes the notice", async () => {
  const recordedRefusal = (message) => refusal(409, "aborted", message, {
    recorded: true, replayed: false, generation_changed: false,
  });
  const schedules = {
    "a late refusal after a success": {late: recordedRefusal("Earlier Account refused"), current: answer(204)},
    "a late success after a refusal": {late: answer(204), current: recordedRefusal("Current Account refused")},
    "a late unrecorded refusal after a success": {
      late: refusal(403, "permission_denied", "Earlier Account not permitted"), current: answer(204),
    },
  };
  for (const [name, schedule] of Object.entries(schedules)) {
    const {env} = await started();
    const command = held();
    env.commandAnswers.push(command.answer);
    await click(env.node("#take"));
    env.channel = channel({viewer_account_id: 2});
    env.streams[0].emit("invalidate");
    await flush();
    env.commandAnswers.push(schedule.current);
    await click(env.node("#take"));
    const notice = env.node("#program-notice").textContent;
    command.release(schedule.late);
    await flush();
    assert.equal(env.node("#program-notice").textContent, notice, name);
  }
});

// Review schedule: the answer of an attempt of Account 1 is lost after the
// page was suspended and resumed for Account 1 again. The page reads once
// more, so Dismiss comes without an operator action.
test("a late lost answer of the current Account makes its entry dismissible", async () => {
  const {env} = await started();
  const command = held();
  env.commandAnswers.push(command.answer);
  await click(env.node("#take"));
  env.readAnswers.push(refusal(401, "unauthenticated", "Sign in"));
  env.visibility();
  await flush();
  // The suspension read again at once and resumed for Account 1.
  assert.equal(env.streams.length, 2);
  assert.equal(env.openStreams()[0], env.streams[1]);
  env.openStreams()[0].emit("invalidate");
  await flush();
  assert.equal(env.due().length, 0);
  const reads = env.reads().length;
  const posts = env.posts().length;
  command.release(answer(504, "gateway timeout"));
  await flush();
  assert.equal(env.reads().length, reads + 1);
  assert.ok(env.pendingButton("Dismiss"));
  assert.equal(env.posts().length, posts);
});

// A refusal that suspends a live page reads again at once. It schedules
// no second read, so the backoff starts only if that read fails too.
test("a refusal that suspends a live page reads again and schedules nothing", async () => {
  const {env} = await started();
  const recovery = held();
  env.readAnswers.push(refusal(403, "permission_denied", "Not permitted"), recovery.answer);
  const reads = env.reads().length;
  env.visibility();
  await flush();
  assert.equal(env.reads().length, reads + 2);
  assert.equal(env.due().length, 0);
  recovery.release(refusal(403, "permission_denied", "Not permitted"));
  await flush();
  assert.equal(env.due().map((timer) => timer.delay).join(","), "1000");
});

// A late lost answer keeps the read backoff: when a read is already
// scheduled, the page waits for it.
test("a late lost answer of the current Account waits for a scheduled read", async () => {
  const {env} = await started();
  const command = held();
  env.commandAnswers.push(command.answer);
  await click(env.node("#take"));
  env.readAnswers.push(refusal(401, "unauthenticated", "Sign in"), answer(200, {channel: env.channel}), new Error("offline"));
  env.visibility();
  await flush();
  env.openStreams()[0].emit("invalidate");
  await flush();
  assert.equal(env.due().map((timer) => timer.delay).join(","), "1000");
  const reads = env.reads().length;
  command.release(answer(504, "gateway timeout"));
  await flush();
  assert.equal(env.reads().length, reads);
  assert.equal(env.pendingButton("Dismiss"), undefined);
  env.fire(env.due()[0]);
  await flush();
  assert.ok(env.pendingButton("Dismiss"));
});

// Stream events never supersede an outstanding read. A burst of them
// while a read is slow gives that read and one trailing read, so a busy
// Program still applies a read result in each read latency.
test("a burst of stream events during a read applies it and sends one trailing read", async () => {
  const {env} = await started();
  const slow = held();
  env.readAnswers.push(slow.answer);
  const reads = env.reads().length;
  for (let index = 0; index < 10; index++) env.streams[0].emit("invalidate");
  await flush();
  assert.equal(env.reads().length, reads + 1);
  const trailing = held();
  env.readAnswers.push(trailing.answer);
  slow.release(answer(200, {channel: channel({live_state_revision: 8})}));
  await flush();
  assert.equal(env.node('[data-item="programOutput"]').dataset.revision, "8");
  assert.equal(env.reads().length, reads + 2);
  // A second burst during the trailing read gives one more read.
  env.channel = channel({live_state_revision: 9});
  for (let index = 0; index < 10; index++) env.streams[0].emit("invalidate");
  await flush();
  assert.equal(env.reads().length, reads + 2);
  trailing.release(answer(200, {channel: channel({live_state_revision: 9})}));
  await flush();
  assert.equal(env.node('[data-item="programOutput"]').dataset.revision, "9");
  assert.equal(env.reads().length, reads + 3);
  await flush();
  assert.equal(env.reads().length, reads + 3);
  assert.equal(env.posts().length, 0);
  // When the outstanding read fails, its retry is the trailing read, and
  // the backoff stays.
  const failing = held();
  env.readAnswers.push(failing.answer);
  env.streams[0].emit("invalidate");
  env.streams[0].emit("invalidate");
  await flush();
  failing.release(answer(503, ""));
  await flush();
  assert.equal(env.reads().length, reads + 4);
  assert.equal(env.due().map((timer) => timer.delay).join(","), "1000");
});

// An Account event does supersede an outstanding read: the answer of the
// outstanding read is dropped, and the page stays suspended.
test("an Account refusal during an outstanding read supersedes it", async () => {
  const {env} = await started();
  env.commandAnswers.push(new Error("timeout"));
  await click(env.node("#take"));
  const staleRetry = env.pendingButton("Retry exact Take");
  const outstanding = held();
  env.readAnswers.push(outstanding.answer, refusal(403, "permission_denied", "Not permitted"));
  env.streams[0].emit("invalidate");
  await flush();
  const reads = env.reads().length;
  env.commandAnswers.push(refusal(409, "account_mismatch", "Another Account"));
  await click(env.node("#take"));
  assert.equal(env.reads().length, reads + 1);
  assertSuspended(env, "after the refusal");
  const posts = env.posts().length;
  outstanding.release(answer(200, {channel: env.channel}));
  await flush();
  assertSuspended(env, "after the outstanding read");
  await click(staleRetry);
  assert.equal(env.posts().length, posts);
  assert.equal(env.reads().length, reads + 1);
});

// Review schedule: Account 1 has an uncertain Take, and a read that a
// stream event started is slow. Account 2 signs in in another tab and
// makes the page visible. The visible page reads at once, and its answer
// hides the command of Account 1 before the slow read answers.
test("a page that becomes visible reads at once and hides the commands of an earlier Account", async () => {
  const {env} = await started();
  env.commandAnswers.push(new Error("timeout"));
  await click(env.node("#take"));
  const staleRetry = env.pendingButton("Retry exact Take");
  const slow = held();
  env.readAnswers.push(slow.answer);
  env.streams[0].emit("invalidate");
  await flush();
  const reads = env.reads().length;
  const posts = env.posts().length;
  env.channel = channel({viewer_account_id: 2});
  env.visibility();
  await flush();
  // The visible page reads at once; its answer suspends the page, which
  // reads again and resumes for Account 2.
  assert.equal(env.reads().length, reads + 2);
  assert.equal(env.pendingText(), "");
  await click(staleRetry);
  assert.equal(env.posts().length, posts);
  slow.release(answer(200, {channel: channel({viewer_account_id: 1})}));
  await flush();
  assert.equal(env.pendingText(), "");
  await click(staleRetry);
  assert.equal(env.posts().length, posts);
  await click(env.node("#take"));
  assert.equal(env.posts().length, posts + 1);
  assert.equal(JSON.parse(env.posts().at(-1).init.body).expected_account_id, 2);
});

// Review schedule: a late reload_required answer of a command of Account
// 1 arrives after Account 2 got a notice. It neither reloads the page of
// Account 2 nor replaces its notice, whether the browser keeps the reload
// flag or denies storage.
test("a late reload_required answer of an earlier epoch neither reloads nor changes the notice", async () => {
  const storages = {
    "storage available": (env) => env.sessionStorage,
    "storage denied": () => ({
      getItem() {
        throw new Error("storage denied");
      },
      setItem() {
        throw new Error("storage denied");
      },
    }),
  };
  for (const [name, storage] of Object.entries(storages)) {
    const env = fakeEnvironment();
    env.sessionStorage = storage(env);
    await started(env);
    const command = held();
    env.commandAnswers.push(command.answer);
    await click(env.node("#take"));
    env.channel = channel({viewer_account_id: 2});
    env.streams[0].emit("invalidate");
    await flush();
    env.commandAnswers.push(refusal(403, "permission_denied", "Current Account not permitted"));
    await click(env.node("#take"));
    const notice = env.node("#program-notice").textContent;
    assert.match(notice, /Current Account not permitted/, name);
    command.release(answer(409, {code: "reload_required", message: "Reload", request_id: "R"}, "build-b"));
    await flush();
    assert.equal(env.reloads, 0, name);
    assert.equal(env.node("#program-notice").textContent, notice, name);
  }
});

// Review schedule: the Take of Account 1 is slow. The page is suspended
// and resumes for Account 1. The read of the stream connect fails and
// schedules a retry. Before the retry, a visible page starts a read. The
// lost answer of the Take arrives, and then that read succeeds and
// cancels the retry. A trailing read makes the entry dismissible.
test("a late lost answer during an outstanding read gets a trailing read despite a retry timer", async () => {
  const {env} = await started();
  const command = held();
  env.commandAnswers.push(command.answer);
  await click(env.node("#take"));
  env.readAnswers.push(refusal(401, "unauthenticated", "Sign in"));
  env.visibility();
  await flush();
  assert.equal(env.openStreams().length, 1);
  env.readAnswers.push(answer(503, ""));
  env.openStreams()[0].emit("invalidate");
  await flush();
  assert.equal(env.due().map((timer) => timer.delay).join(","), "1000");
  const visible = held();
  env.readAnswers.push(visible.answer);
  env.visibility();
  await flush();
  command.release(answer(504, "gateway timeout"));
  await flush();
  assert.equal(env.pendingButton("Dismiss"), undefined);
  const reads = env.reads().length;
  visible.release(answer(200, {channel: env.channel}));
  await flush();
  assert.equal(env.reads().length, reads + 1);
  assert.equal(env.due().length, 0);
  assert.ok(env.pendingButton("Dismiss"));
});

// The server binds a stream to the cookie when the stream connects. Here
// Account 2 signs in between the read of Account 1 and the stream connect,
// and Account 1 signs in again before the connect event arrives. The read
// that the connect event would trigger names Account 1, so only the
// Account of the event shows the stream of Account 2.
test("a stream of another Account suspends the page even when reads name the epoch Account", async () => {
  const env = fakeEnvironment();
  env.readAnswers.push(() => {
    const first = answer(200, {channel: channel({viewer_account_id: 1})});
    env.channel = channel({viewer_account_id: 2});
    return first;
  });
  await started(env);
  assert.equal(env.streams.length, 1);
  assert.equal(env.streams[0].account, 2);
  env.channel = channel({viewer_account_id: 1});
  const recovery = held();
  env.readAnswers.push(recovery.answer);
  const reads = env.reads().length;
  env.streams[0].emit("invalidate");
  await flush();
  assert.equal(env.streams[0].closed, true);
  assertSuspended(env, "after the stream of Account 2");
  assert.equal(env.reads().length, reads + 1);
  recovery.release(answer(200, {channel: env.channel}));
  await flush();
  assert.equal(env.streams.length, 2);
  assert.equal(env.openStreams()[0], env.streams[1]);
  env.streams[1].emit("invalidate");
  await flush();
  assert.equal(env.streams.length, 2);
  assert.equal(env.node("#take").disabled, false);
  await click(env.node("#take"));
  assert.equal(JSON.parse(env.posts().at(-1).init.body).expected_account_id, 1);
});

// A command answer of an earlier epoch changes only its own entry. It
// does not suspend the epoch of the Account that is signed in now.
test("a late Account refusal of a command of an earlier Account does not suspend the page", async () => {
  const answers = {
    "account_mismatch": () => refusal(409, "account_mismatch", "Another Account"),
    "unauthenticated": () => refusal(401, "unauthenticated", "Sign in"),
  };
  for (const [name, late] of Object.entries(answers)) {
    const {env} = await started();
    const command = held();
    env.commandAnswers.push(command.answer);
    await click(env.node("#take"));
    env.channel = channel({viewer_account_id: 2});
    env.streams[0].emit("invalidate");
    await flush();
    assert.equal(env.openStreams().length, 1, name);
    const stream = env.openStreams()[0];
    const reads = env.reads().length;
    command.release(late());
    await flush();
    assert.equal(env.reads().length, reads, name);
    assert.equal(env.openStreams()[0], stream, name);
    assert.equal(env.node("#pending-region").hidden, false, name);
    assert.equal(env.node("#take").disabled, false, name);
    assert.doesNotMatch(env.node("#program-notice").textContent, /Sign in|Another Account/, name);
  }
});

// A channel read must name its Account. A read without one cannot start
// an epoch, so the page retries as after a failed read.
test("a channel read without a viewer Account is a failed read", async () => {
  const env = fakeEnvironment();
  env.readAnswers.push(answer(200, {channel: channel({viewer_account_id: null})}));
  await started(env);
  assert.equal(env.streams.length, 0);
  await click(env.node("#take"));
  assert.equal(env.posts().length, 0);
  assert.equal(env.due().map((timer) => timer.delay).join(","), "1000");
  env.fire(env.due()[0]);
  await flush();
  assert.equal(env.openStreams().length, 1);
  assert.equal(env.node("#take").disabled, false);
});

// Each way that the page can send (buttons, timers, stream events and
// reads) sends nothing for a pending command of an earlier Account.
test("no pending command of an earlier Account is ever sent", async () => {
  const {env} = await started();
  env.commandAnswers.push(new Error("timeout"));
  await click(env.node("#take"));
  const first = JSON.parse(env.posts()[0].init.body);
  const staleRetry = env.pendingButton("Retry exact Take");
  env.channel = channel({viewer_account_id: 2});
  env.streams[0].emit("invalidate");
  await flush();
  await click(staleRetry);
  for (const timer of env.due()) env.fire(timer);
  env.visibility();
  env.openStreams()[0].emit("invalidate");
  await flush();
  await click(staleRetry);
  assert.equal(env.posts().length, 1);
  // Account 2 makes and retries its own command.
  env.commandAnswers.push(new Error("timeout"));
  await click(env.node("#take"));
  await click(env.pendingButton("Retry exact Take"));
  // A refusal suspends the page, and a late read cannot resume it.
  const late = held();
  env.readAnswers.push(late.answer, refusal(403, "permission_denied", "Not permitted"));
  env.openStreams()[0].emit("invalidate");
  env.visibility();
  await flush();
  late.release(answer(200, {channel: channel({viewer_account_id: 1})}));
  await flush();
  await click(staleRetry);
  for (const timer of env.due()) env.fire(timer);
  await flush();
  await click(staleRetry);
  assert.equal(env.posts().length, 3);
  for (const post of env.posts()) {
    const body = JSON.parse(post.init.body);
    assert.equal(body.command_id === first.command_id, body.expected_account_id === 1);
  }
});

test("a command that keeps an unrecorded failure can be dismissed after a read", async () => {
  const {env} = await started();
  const failed = () => refusal(500, "internal", "request failed");
  env.commandAnswers.push(failed(), failed(), failed());
  await click(env.node("#take"));
  await click(env.node("#take"));
  await click(env.node("#take"));
  assert.equal(env.posts().length, 3);
  assert.match(env.pendingText(), /Take: no answer yet/);
  const staleDismiss = env.pendingButton("Dismiss");
  await click(staleDismiss);
  assert.equal(env.pendingText(), "");
  assert.match(env.node("#program-notice").textContent, /^Dismissed; the outcome of Take is not known\.$/);
  assert.equal(env.node("#take").textContent, "Take Preview");
  // A Dismiss button of an earlier command never removes a newer one.
  env.commandAnswers.push(failed());
  await click(env.node("#take"));
  await click(staleDismiss);
  assert.match(env.pendingText(), /Take: no answer yet/);
});

test("only the newest read applies, and a failed newest read schedules the next one", async () => {
  const {env, console} = await started();
  const older = held();
  env.readAnswers.push(older.answer);
  const olderRead = console.read();
  env.channel = channel({live_state_revision: 8});
  await console.read();
  older.release(answer(200, {channel: channel({live_state_revision: 7})}));
  await olderRead;
  assert.equal(env.node('[data-item="programOutput"]').dataset.revision, "8");

  const success = held();
  env.readAnswers.push(success.answer, new Error("offline"));
  const pendingRead = console.read();
  await console.read();
  success.release(answer(200, {channel: channel({live_state_revision: 9})}));
  await pendingRead;
  assert.equal(env.node('[data-item="programOutput"]').dataset.revision, "8");
  env.channel = channel({live_state_revision: 9});
  env.fire(env.due().find((timer) => timer.delay === 1000));
  await flush();
  assert.equal(env.node('[data-item="programOutput"]').dataset.revision, "9");

  // A new generation replaces the view even with lower revisions.
  env.channel = channel({control_generation: "generation-2", live_state_revision: 1, control_state_revision: 0});
  await console.read();
  assert.equal(env.node('[data-item="programOutput"]').dataset.revision, "1");
});

test("a failed read retries with backoff", async () => {
  const env = fakeEnvironment();
  env.readAnswers.push(new Error("offline"), refusal(503, "maintenance", "Later"));
  await started(env);
  assert.equal(env.timers.map((timer) => timer.delay).join(","), "1000");
  env.fire(env.timers[0]);
  await flush();
  assert.equal(env.timers.map((timer) => timer.delay).join(","), "1000,2000");
  env.fire(env.timers[1]);
  await flush();
  assert.match(env.node("#connection-status").textContent, /^Live revision 7/);
  // An adopted read resets the backoff.
  env.readAnswers.push(new Error("offline"));
  env.visibility();
  await flush();
  assert.equal(env.due().map((timer) => timer.delay).join(","), "1000");
});

test("a closed stream is recreated once with backoff", async () => {
  const {env} = await started();
  const close = (stream) => {
    stream.readyState = 2;
    stream.emit("error");
    stream.emit("error");
  };
  close(env.streams[0]);
  assert.equal(env.due().map((timer) => timer.delay).join(","), "1000");
  env.fire(env.due()[0]);
  assert.equal(env.streams.length, 2);
  assert.equal(env.openStreams().length, 1);
  close(env.streams[1]);
  assert.equal(env.due().map((timer) => timer.delay).join(","), "2000");
  env.fire(env.due()[0]);
  assert.equal(env.openStreams().length, 1);
  env.streams[2].emit("invalidate");
  await flush();
  // An event of a replaced stream changes nothing.
  close(env.streams[0]);
  assert.equal(env.due().length, 0);
  const reads = env.reads().length;
  env.streams[0].emit("invalidate");
  await flush();
  assert.equal(env.reads().length, reads);
  close(env.streams[2]);
  assert.equal(env.due().map((timer) => timer.delay).join(","), "1000");
});

test("a Revealing Result is read every second while the page is visible", async () => {
  const env = fakeEnvironment();
  env.channel = channel({
    program_output: {
      ref: {kind: "Result", result: {kind: "EventAward", award_key: "best", display_order: 1}},
      title: "Best", result: {status: "Revealing", release: "Held", replay: false},
    },
  });
  await started(env);
  assert.equal(env.due().map((timer) => timer.delay).join(","), "1000");
  env.fire(env.due()[0]);
  await flush();
  assert.equal(env.reads().length, 2);
  assert.equal(env.due().length, 1);
  env.document.hidden = true;
  env.fire(env.due()[0]);
  await flush();
  assert.equal(env.reads().length, 2);
  assert.equal(env.due().length, 0);
  // A hidden page schedules no Revealing read.
  env.streams[0].emit("invalidate");
  await flush();
  assert.equal(env.reads().length, 3);
  assert.equal(env.due().length, 0);
  env.document.hidden = false;
  env.channel = channel();
  env.visibility();
  await flush();
  assert.equal(env.reads().length, 4);
  assert.equal(env.due().length, 0);
});

test("items compare by their complete reference", async () => {
  const env = fakeEnvironment();
  const award = (order) => ({
    ref: {kind: "Result", result: {kind: "EventAward", award_key: "best", display_order: order}},
    title: "Best",
  });
  const entry = {ref: {kind: "Entry", entry_id: 4}, title: "Aurora"};
  const retry = {ref: {kind: "Entry", entry_id: 4, retry: true}, title: "Aurora"};
  env.channel = channel({items: [award(1), award(2), entry, retry], preview: award(2)});
  await started(env);
  const pressed = () => env.node("#program-items").buttons().map((button) => button.getAttribute("aria-pressed")).join(",");
  assert.equal(pressed(), "false,true,false,false");
  env.channel = channel({items: [award(1), award(2), entry, retry], preview: retry});
  env.streams[0].emit("invalidate");
  await flush();
  assert.equal(pressed(), "false,false,false,true");
  await click(env.node("#program-items").buttons()[0]);
  assert.equal(JSON.stringify(JSON.parse(env.posts()[0].init.body).item), JSON.stringify(award(1).ref));
});

test("an unchanged read keeps keyboard focus on the item", async () => {
  const {env, console} = await started();
  const beacon = env.node("#program-items").buttons()[3];
  beacon.focus();
  await console.read();
  assert.ok(env.node("#program-items").buttons()[3] === beacon);
  env.channel = channel({live_state_revision: 8});
  await console.read();
  const rebuilt = env.node("#program-items").buttons()[3];
  assert.ok(rebuilt !== beacon);
  assert.ok(env.document.activeElement === rebuilt);
});

test("a visible page reads again", async () => {
  const {env} = await started();
  env.document.hidden = true;
  env.visibility();
  env.document.hidden = false;
  env.visibility();
  await flush();
  assert.equal(env.reads().length, 2);
});

test("a takeover asks once and its retry sends the same bytes", async () => {
  const {env} = await started();
  const takeover = env.document.controls[3];
  env.confirmAnswer = false;
  await click(takeover);
  assert.equal(env.posts().length, 0);
  env.confirmAnswer = true;
  env.commandAnswers.push(new Error("offline"));
  await click(takeover);
  await click(takeover);
  assert.equal(env.confirms.length, 2);
  const [first, second] = env.posts();
  assert.equal(second.init.body, first.init.body);
  assert.equal(JSON.parse(first.init.body).confirmed, true);
});

test("Result buttons show the actions that the Result on stage offers", async () => {
  const env = fakeEnvironment();
  env.channel = resultChannel();
  const {console} = await started(env);
  const shown = () => env.document.results
    .filter((button) => !button.hidden)
    .map((button) => button.textContent)
    .join(",");
  const output = env.channel.program_output;
  assert.equal(shown(), "Reveal Best,Skip to final Best,Skip from stage Best");
  const cases = [
    ["Revealing", "Skip to final Best,Skip from stage Best"],
    ["Revealed", "Replay reveal Best,Skip from stage Best"],
    ["Skipped", "Skip from stage Best"],
  ];
  for (const [status, want] of cases) {
    env.channel = resultChannel({program_output: withStatus(output, status)});
    await console.read();
    assert.equal(shown(), want, status);
  }
  // Skip from stage needs a Pending Result that is both Preview and Next.
  env.channel = resultChannel({preview: env.channel.current});
  await console.read();
  assert.equal(shown(), "Reveal Best,Skip to final Best");
  const later = resultChannel().next;
  env.channel = resultChannel({
    preview: {...later, ref: {...later.ref, result: {...later.ref.result, display_order: 3}}},
  });
  await console.read();
  assert.equal(shown(), "Reveal Best,Skip to final Best");
  env.channel = resultChannel({preview: withStatus(resultChannel().next, "Skipped")});
  await console.read();
  assert.equal(shown(), "Reveal Best,Skip to final Best");
  env.channel = resultChannel({preview_unavailable: true});
  await console.read();
  assert.equal(shown(), "Reveal Best,Skip to final Best");
  // Only the connected Control Owner sees Result actions.
  for (const owner of [
    {account_id: 2, name: "Other", connected: true},
    {account_id: 1, name: "Ada Admin", connected: false},
    undefined,
  ]) {
    env.channel = resultChannel({control_owner: owner});
    await console.read();
    assert.equal(shown(), "", JSON.stringify(owner));
    for (const button of env.document.results) await click(button);
  }
  // An Entry on stage offers no Result action.
  env.channel = channel();
  await console.read();
  assert.equal(shown(), "");
  for (const button of env.document.results) await click(button);
  assert.equal(env.posts().length, 0);
});

test("a Result action names its Result by the complete reference", async () => {
  const env = fakeEnvironment();
  env.channel = resultChannel();
  await started(env);
  await click(env.document.results[0]);
  const [reveal] = env.posts();
  assert.equal(reveal.url, "/crew/program/2/result-action");
  const body = JSON.parse(reveal.init.body);
  assert.equal(body.action, "Reveal");
  assert.equal(JSON.stringify(body.item), JSON.stringify(env.channel.program_output.ref));
  assert.equal(body.control_generation, "generation-fixture");
  assert.equal(body.expected_program_revision, 9);
  assert.equal(body.expected_control_state_revision, 4);
  assert.equal(body.expected_account_id, 1);
  // The Pending Result with the same title is a different item.
  await click(env.document.results[3]);
  const skip = JSON.parse(env.posts()[1].init.body);
  assert.equal(skip.action, "SkipFromStage");
  assert.equal(JSON.stringify(skip.item), JSON.stringify(env.channel.next.ref));
  assert.ok(!api.sameRef(skip.item, body.item));
});

test("Skip from stage asks once and names the position", async () => {
  const env = fakeEnvironment();
  env.channel = resultChannel();
  await started(env);
  const skip = env.document.results[3];
  env.confirmAnswer = false;
  await click(skip);
  assert.equal(env.posts().length, 0);
  assert.equal(env.confirms[0], "Skip Best (position 2) from stage? It is still published at ceremony end.");
  env.confirmAnswer = true;
  env.commandAnswers.push(new Error("offline"));
  await click(skip);
  assert.equal(skip.textContent, "Retry exact Skip from stage Best");
  await click(skip);
  assert.equal(env.confirms.length, 2);
  const [first, second] = env.posts();
  assert.equal(second.init.body, first.init.body);
  // Other Result actions never ask.
  await click(env.document.results[0]);
  assert.equal(env.confirms.length, 2);
});

test("a pending Reveal keeps its retry after its button is hidden", async () => {
  const env = fakeEnvironment();
  env.channel = resultChannel();
  await started(env);
  const revealing = resultChannel({program_output: withStatus(resultChannel().program_output, "Revealing")});
  env.commandAnswers.push(new Error("timeout"));
  env.readAnswers.push(answer(200, {channel: revealing}));
  await click(env.document.results[0]);
  assert.equal(env.document.results[0].hidden, true);
  const retry = env.pendingButton("Retry exact Reveal Best");
  assert.ok(retry);
  await click(retry);
  const [first, second] = env.posts();
  assert.equal(second.init.body, first.init.body);
  assert.equal(env.pendingText(), "");
});

test("a pending action on one Result does not repeat on another Result", async () => {
  const env = fakeEnvironment();
  env.channel = resultChannel();
  const {console} = await started(env);
  env.commandAnswers.push(new Error("timeout"));
  await click(env.document.results[0]);
  assert.equal(env.document.results[0].textContent, "Retry exact Reveal Best");
  const other = {...resultChannel().next, result: {...resultChannel().next.result, status: "Taken"}};
  env.channel = resultChannel({program_output: other});
  await console.read();
  assert.equal(env.document.results[0].textContent, "Reveal Best");
  await click(env.document.results[0]);
  const bodies = env.posts().map((request) => JSON.parse(request.init.body));
  assert.equal(bodies.length, 2);
  assert.notEqual(bodies[1].command_id, bodies[0].command_id);
  assert.equal(bodies[1].item.result.display_order, 2);
});

test("a suspended page sends no Result action", async () => {
  const env = fakeEnvironment();
  env.channel = resultChannel();
  await started(env);
  env.commandAnswers.push(refusal(409, "account_mismatch", "Another Account is signed in."));
  // The suspension reads at once, and the attempt reads after its answer.
  env.readAnswers.push(refusal(403, "permission_denied", "denied"), refusal(403, "permission_denied", "denied"));
  await click(env.document.results[0]);
  assert.ok(env.document.results.every((button) => button.disabled || button.hidden));
  await click(env.document.results[0]);
  await click(env.document.results[3]);
  assert.equal(env.posts().length, 1);
  assert.equal(env.confirms.length, 0);
});

test("Disconnect shows only for the connected owner and keeps control", async () => {
  const {env, console} = await started();
  const disconnect = env.document.controls[4];
  assert.equal(disconnect.hidden, false);
  assert.equal(disconnect.textContent, "Mark me disconnected");
  assert.equal(env.node("#disconnect-hint").hidden, false);
  await click(disconnect);
  const body = JSON.parse(env.posts()[0].init.body);
  assert.equal(body.action, "Disconnect");
  assert.equal(body.confirmed, false);
  assert.equal(body.expected_account_id, 1);
  for (const owner of [
    {account_id: 1, name: "Ada Admin", connected: false},
    {account_id: 2, name: "Other", connected: true},
    undefined,
  ]) {
    env.channel = channel({control_owner: owner});
    await console.read();
    assert.equal(disconnect.hidden, true, JSON.stringify(owner));
    assert.equal(env.node("#disconnect-hint").hidden, true);
    await click(disconnect);
  }
  assert.equal(env.posts().length, 1);
});
