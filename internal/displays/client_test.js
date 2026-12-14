const assert = require("node:assert/strict");
const fs = require("node:fs");
const test = require("node:test");
const vm = require("node:vm");

const clientSource = fs.readFileSync(
  new URL("./client.js", `file://${__filename}`),
  "utf8",
);
const markupVersion = "beamers.display.markup.v1";
const fixtureStart = Date.parse("2026-08-21T09:30:00.000Z");
// Browsers store a timer delay as a signed 32-bit integer, and a longer
// delay fires at once.
const maximumTimerDelay = 2147483647;

// Frame fixtures are the unbound markup that the Go renderer writes, so the
// client binds real server markup.
function fixture(name) {
  return JSON.parse(fs.readFileSync(
    new URL(`./testdata/frames/${name}.json`, `file://${__filename}`),
    "utf8",
  ));
}

// withRotationSeconds changes the rotation interval of a fixture's markup.
function withRotationSeconds(markup, seconds) {
  return markup.replace(/data-rotation-seconds="\d+"/, `data-rotation-seconds="${seconds}"`);
}

// showRotationPage marks one rotation page visible in a fixture's markup, as
// the templ renders the first page visible.
function showRotationPage(markup, key) {
  return markup
    .replace(/<article data-rotation-page(?: hidden)?/g, "<article data-rotation-page hidden")
    .replace(
      new RegExp(`<article data-rotation-page hidden([^>]*data-rotation-key="${key}")`),
      "<article data-rotation-page$1",
    );
}

function iso(milliseconds) {
  return new Date(milliseconds).toISOString();
}

// The fake DOM is one linked graph. A failed assert.equal on two nodes
// inspects that graph and can use memory without bound, so node identity
// is checked without inspection.
function assertSameNode(actual, expected) {
  assert.ok(actual === expected, "the document shows another node than expected");
}

function assertOtherNode(actual, unexpected) {
  assert.ok(actual !== unexpected, "the document still shows the earlier node");
}

test("startup binds the entry document and runs without any frame", async () => {
  const browser = await startBrowser({
    entry: "crew-overview",
    frames: [{fail: true}],
  });
  const main = browser.document.querySelector("main");
  const clock = main.querySelector("time[data-display-clock]");
  const timer = main.querySelector("time[data-stage-timer-clock]");
  const bar = main.querySelector("div.display-progress");
  const pages = main.querySelectorAll("article[data-rotation-page]");
  assert.equal(clock.textContent, "11:30");
  assert.equal(timer.textContent, "45:00");
  assert.equal(bar.style.properties.get("--display-progress"), "0.4");
  assert.deepEqual(pages.map((page) => page.hidden), [false, true, true]);

  await browser.advance(61000);
  assertSameNode(browser.document.querySelector("main"), main);
  assert.equal(clock.textContent, "11:31");
  assert.equal(timer.textContent, "43:59");
  assert.notEqual(bar.style.properties.get("--display-progress"), "0.4");
  assert.equal(pages.filter((page) => !page.hidden).length, 1);
  assert.equal(pages[0].hidden, true);
  assert.equal(browser.acknowledgments.length, 0);
  assert.equal(browser.indicator.dataset.connection, "disconnected");
});

test("an equivalent first frame keeps the entry document and acknowledges it", async () => {
  const browser = await startBrowser({entry: "event-overview", frames: [{fixture: "event-overview"}]});
  const main = browser.document.querySelector("main");
  assertSameNode(browser.document.querySelector("main"), browser.entryMain);
  assert.equal(main.getAttribute("data-stream-id"), "stream-1");
  assert.equal(main.getAttribute("data-stream-position"), "1");
  assert.equal(main.getAttribute("data-frame-sequence"), "1");
  assert.deepEqual(browser.acknowledgments.map((body) => body.acknowledgment_proof), ["proof-1"]);
  assert.deepEqual(Object.keys(browser.acknowledgments[0]).sort(), [
    "acknowledgment_proof",
    "clock_offset_milliseconds",
    "clock_uncertainty_milliseconds",
    "renderer_unstable",
  ]);
  assert.ok(Number.isInteger(browser.acknowledgments[0].clock_offset_milliseconds));
  assert.ok(Number.isInteger(browser.acknowledgments[0].clock_uncertainty_milliseconds));
  assert.equal(browser.acknowledgments[0].renderer_unstable, false);
  assert.equal(browser.eventSources.length, 1);
  assert.match(browser.eventSources[0].url, /stream_id=stream-1&after=1$/);
});

test("transport failure retains the frame and requests a frame before reconnecting", async () => {
  const browser = await startBrowser({entry: "standby", frames: [{fixture: "standby"}]});
  const committed = browser.document.querySelector("main");
  browser.eventSources[0].emit("open");
  assert.equal(browser.indicator.dataset.connection, "connected");

  browser.eventSources[0].emit("error");
  assertSameNode(browser.document.querySelector("main"), committed);
  assert.equal(browser.indicator.dataset.connection, "disconnected");
  assert.equal(browser.eventSources[0].closed, true);

  await browser.advance(500);
  assert.equal(browser.frameRequests, 2);
  assert.equal(browser.eventSources.length, 2);
  assertSameNode(browser.document.querySelector("main"), committed);
});

test("frame failure retains the frame and retries with bounded backoff", async () => {
  const browser = await startBrowser({
    entry: "standby",
    frames: [{fail: true}, {fixture: "location-signage"}],
  });
  assertSameNode(browser.document.querySelector("main"), browser.entryMain);
  assert.equal(browser.eventSources.length, 0);
  assert.equal(browser.indicator.dataset.connection, "disconnected");
  assert.ok(browser.timerDelays().includes(500));

  await browser.advance(499);
  assert.equal(browser.frameRequests, 1);
  await browser.advance(1);
  assert.equal(browser.frameRequests, 2);
  assert.equal(browser.eventSources.length, 1);
  assertOtherNode(browser.document.querySelector("main"), browser.entryMain);
});

test("maintenance retains the frame and reports Stale instead of Disconnected", async () => {
  const browser = await startBrowser({
    entry: "standby",
    frames: [{status: 503, maintenance: "upgrade"}, {fixture: "standby"}],
  });
  assertSameNode(browser.document.querySelector("main"), browser.entryMain);
  assert.equal(browser.eventSources.length, 0);
  assert.equal(browser.indicator.dataset.connection, "stale");
  assert.equal(browser.indicator.textContent, "Stale during maintenance. Retrying…");

  await browser.advance(500);
  assert.equal(browser.frameRequests, 2);
  assert.equal(browser.eventSources.length, 1);
});

for (const kind of ["upgrade", "restore", "shutdown"]) {
  test(`${kind} maintenance keeps Stale across failed retries until a frame arrives`, async () => {
    const browser = await startBrowser({
      entry: "standby",
      frames: [
        {status: 503, maintenance: kind},
        {fail: true},
        {status: 503},
        {fixture: "standby"},
      ],
    });
    assert.equal(browser.indicator.dataset.connection, "stale");
    await browser.advance(500);
    assert.equal(browser.frameRequests, 2);
    assert.equal(browser.indicator.dataset.connection, "stale");
    await browser.advance(1000);
    assert.equal(browser.frameRequests, 3);
    assert.equal(browser.indicator.dataset.connection, "stale");
    await browser.advance(2000);
    assert.equal(browser.frameRequests, 4);
    assert.equal(browser.indicator.dataset.connection, "connecting");
    browser.eventSources[0].emit("open");
    assert.equal(browser.indicator.dataset.connection, "connected");
  });
}

test("a stream failure during maintenance keeps Stale", async () => {
  const browser = await startBrowser({
    entry: "standby",
    frames: [{fixture: "standby"}, {status: 503, maintenance: "restore"}],
  });
  browser.eventSources[0].emit("open");
  browser.invalidate();
  await browser.flush();
  assert.equal(browser.indicator.dataset.connection, "stale");
  browser.eventSources[0].emit("error");
  assert.equal(browser.indicator.dataset.connection, "stale");
});

test("a refused credential ends the Stale latch", async () => {
  const browser = await startBrowser({
    entry: "standby",
    frames: [{status: 503, maintenance: "upgrade"}, {status: 401}],
  });
  assert.equal(browser.indicator.dataset.connection, "stale");
  await browser.advance(500);
  assert.equal(browser.frameRequests, 2);
  assert.equal(browser.indicator.dataset.connection, "disconnected");
});

test("a maintenance answer to the preflight keeps Stale, and a version answer ends it", async () => {
  const hanging = await startBrowser({
    entry: "standby",
    frames: [{fixture: "standby"}, {status: 503, maintenance: "upgrade"}],
    preflight: {hang: true},
  });
  hanging.invalidate();
  await hanging.flush();
  assert.equal(hanging.indicator.dataset.connection, "stale");
  hanging.invalidate({markup_version: "beamers.display.markup.v2"});
  await hanging.flush();
  assert.equal(hanging.entryRequests, 1);
  assert.equal(hanging.indicator.dataset.connection, "stale");

  const maintained = await startBrowser({
    entry: "standby",
    frames: [{fixture: "standby"}, {status: 503, maintenance: "upgrade"}],
    preflight: {maintenance: "upgrade"},
  });
  maintained.eventSources[0].emit("open");
  maintained.invalidate({markup_version: "beamers.display.markup.v2"});
  await maintained.flush();
  assert.equal(maintained.entryRequests, 1);
  assert.equal(maintained.reloads, 0);
  assert.equal(maintained.indicator.dataset.connection, "stale");
  await maintained.advance(500);
  assert.equal(maintained.frameRequests, 2);
  assert.equal(maintained.indicator.dataset.connection, "stale");

  const answered = await startBrowser({
    entry: "standby",
    frames: [{fixture: "standby"}, {status: 503, maintenance: "upgrade"}],
    preflight: {asset: "asset-current", markup: markupVersion},
  });
  answered.invalidate();
  await answered.flush();
  assert.equal(answered.indicator.dataset.connection, "stale");
  answered.invalidate({markup_version: "beamers.display.markup.v2"});
  await answered.flush();
  assert.equal(answered.entryRequests, 1);
  assert.equal(answered.reloads, 0);
  assert.equal(answered.indicator.dataset.connection, "disconnected");
});

test("a maintenance answer to an acknowledgment sets Stale and is not a refusal", async () => {
  const browser = await startBrowser({
    entry: "standby",
    frames: [{fixture: "standby"}],
    acknowledgmentStatuses: [{status: 503, maintenance: "shutdown"}],
  });
  assert.equal(browser.indicator.dataset.connection, "stale");
  for (let refresh = 0; refresh < 3; refresh++) {
    browser.invalidate();
    await browser.flush();
  }
  assert.equal(browser.frameRequests, 4);
  assert.equal(browser.indicator.dataset.connection, "stale");
  assert.equal(browser.html.dataset.acknowledgment, undefined);
  // An open stream is not an authoritative answer.
  browser.eventSources[0].emit("open");
  assert.equal(browser.indicator.dataset.connection, "stale");
});

test("a maintenance answer that arrives while a frame body loads keeps Stale", async () => {
  const browser = await startBrowser({
    entry: "standby",
    frames: [{fixture: "standby"}, {fixture: "location-signage", bodyDeferred: true}],
    acknowledgmentStatuses: [{status: 503, maintenance: "shutdown", deferred: true}],
  });
  browser.eventSources[0].emit("open");
  assert.equal(browser.indicator.dataset.connection, "connected");
  browser.invalidate();
  await browser.flush();
  assert.equal(browser.frameRequests, 2);
  browser.releaseAcknowledgment();
  await browser.flush();
  assert.equal(browser.indicator.dataset.connection, "stale");
  browser.releaseBody();
  await browser.flush();
  assertOtherNode(browser.document.querySelector("main"), browser.entryMain);
  assert.equal(browser.indicator.dataset.connection, "stale");
});

test("a 200 frame clears Stale only after its body is read and valid", async () => {
  const browser = await startBrowser({
    entry: "standby",
    frames: [
      {status: 503, maintenance: "upgrade"},
      {fixture: "standby", nextRefreshAt: "soon"},
      {fixture: "location-signage", bodyDeferred: true},
    ],
  });
  assert.equal(browser.indicator.dataset.connection, "stale");
  await browser.advance(500);
  assert.equal(browser.frameRequests, 2);
  assert.equal(browser.indicator.dataset.connection, "stale");
  await browser.advance(1000);
  assert.equal(browser.frameRequests, 3);
  assert.equal(browser.indicator.dataset.connection, "stale");
  browser.releaseBody();
  await browser.flush();
  assertOtherNode(browser.document.querySelector("main"), browser.entryMain);
  assert.notEqual(browser.indicator.dataset.connection, "stale");
});

test("a preflight that started before a maintenance answer keeps Stale and never reloads", async () => {
  // The preflight names the versions of the invalidation, so only the
  // maintenance answer keeps the client from reloading.
  const browser = await startBrowser({
    entry: "standby",
    frames: [{fixture: "standby"}],
    acknowledgmentStatuses: [{status: 503, maintenance: "upgrade", deferred: true}],
    preflight: {deferred: true, asset: "asset-current", markup: "beamers.display.markup.v2"},
  });
  browser.invalidate({markup_version: "beamers.display.markup.v2"});
  await browser.flush();
  assert.equal(browser.entryRequests, 1);
  browser.releaseAcknowledgment();
  await browser.flush();
  assert.equal(browser.indicator.dataset.connection, "stale");
  browser.releasePreflight();
  await browser.flush();
  assert.equal(browser.reloads, 0);
  assert.equal(browser.indicator.dataset.connection, "stale");
});

test("a preflight that names the versions after maintenance reloads", async () => {
  const browser = await startBrowser({
    entry: "standby",
    frames: [{fixture: "standby"}],
    acknowledgmentStatuses: [{status: 503, maintenance: "upgrade"}],
    preflight: {deferred: true, asset: "asset-current", markup: "beamers.display.markup.v2"},
  });
  assert.equal(browser.indicator.dataset.connection, "stale");
  browser.invalidate({markup_version: "beamers.display.markup.v2"});
  await browser.flush();
  browser.releasePreflight();
  await browser.flush();
  assert.equal(browser.reloads, 1);
});

for (const [name, spec] of [
  ["a renderer failure", {main: "<div>no main</div>", digest: "malformed"}],
  ["an invalid frame", {nextRefreshAt: "soon"}],
]) {
  test(`${name} while maintenance is latched keeps Stale`, async () => {
    const browser = await startBrowser({
      entry: "standby",
      frames: [{fixture: "standby"}, {fixture: "standby", bodyDeferred: true, ...spec}],
      acknowledgmentStatuses: [{status: 503, maintenance: "shutdown", deferred: true}],
    });
    browser.eventSources[0].emit("open");
    browser.invalidate();
    await browser.flush();
    assert.equal(browser.frameRequests, 2);
    browser.releaseAcknowledgment();
    await browser.flush();
    assert.equal(browser.indicator.dataset.connection, "stale");
    browser.releaseBody();
    await browser.flush();
    assert.equal(browser.indicator.dataset.connection, "stale");
    assert.equal(browser.indicator.textContent, "Stale during maintenance. Retrying…");
  });
}

test("one acknowledgment is in flight, and only the newest proof waits", async () => {
  const browser = await startBrowser({
    entry: "standby",
    frames: [{fixture: "standby"}],
    acknowledgmentStatuses: [{status: 204, deferred: true}, 204],
  });
  for (let refresh = 0; refresh < 3; refresh++) {
    browser.invalidate();
    await browser.flush();
  }
  assert.equal(browser.frameRequests, 4);
  assert.equal(browser.acknowledgments.length, 1);
  assert.equal(browser.maximumAcknowledgmentsInFlight, 1);
  browser.releaseAcknowledgment();
  await browser.flush();
  assert.equal(browser.acknowledgments.length, 2);
  assert.ok(browser.acknowledgments[1].acknowledgment_proof === browser.lastProof(), "the waiting acknowledgment is not the newest proof");
  assert.equal(browser.maximumAcknowledgmentsInFlight, 1);
});

test("an acknowledgment that never answers is aborted after five seconds", async () => {
  const browser = await startBrowser({
    entry: "standby",
    frames: [{fixture: "standby"}],
    acknowledgmentStatuses: [{status: 204, hang: true}, 204],
  });
  browser.invalidate();
  await browser.flush();
  await browser.advance(4999);
  assert.equal(browser.acknowledgments.length, 1);
  await browser.advance(1);
  assert.equal(browser.acknowledgmentAborts, 1);
  assert.equal(browser.acknowledgments.length, 2);
  assert.ok(browser.acknowledgments[1].acknowledgment_proof === browser.lastProof(), "the waiting acknowledgment is not the newest proof");
});

test("a clock offset beyond the accepted limit is reported at the limit", async () => {
  const day = 24 * 60 * 60 * 1000;
  for (const [skew, reported] of [[2 * day, day], [-2 * day, -day]]) {
    const browser = await startBrowser({
      entry: "standby",
      frames: [{fixture: "standby", serverSkew: skew}],
    });
    assert.equal(browser.acknowledgments[0].clock_offset_milliseconds, reported);
  }
});

test("invalidation requests a frame instead of treating SSE as authority", async () => {
  const browser = await startBrowser({
    entry: "standby",
    frames: [{fixture: "standby"}, {fixture: "location-signage", position: 9}],
  });
  const committed = browser.document.querySelector("main");
  browser.invalidate({stream_position: 9});
  assertSameNode(browser.document.querySelector("main"), committed);
  await browser.flush();
  assert.equal(browser.frameRequests, 2);
  assertOtherNode(browser.document.querySelector("main"), committed);
  assert.equal(browser.document.querySelector("main").getAttribute("data-stream-position"), "9");
});

test("three refused credentials start the preflight, and transport failures never do", async () => {
  const failing = await startBrowser({entry: "standby", frames: [{fail: true}]});
  await failing.advance(60000);
  assert.ok(failing.frameRequests > 3);
  assert.equal(failing.entryRequests, 0);

  const refused = await startBrowser({
    entry: "standby",
    frames: [{status: 401}],
    preflight: {hang: true},
  });
  assert.equal(refused.entryRequests, 0);
  await refused.advance(500);
  assert.equal(refused.entryRequests, 0);
  await refused.advance(1000);
  assert.equal(refused.frameRequests, 3);
  assert.equal(refused.entryRequests, 1);
});

test("frameIsNewer orders by sequence within a stream and by request across streams", async () => {
  const browser = await startBrowser({frames: [{fail: true}]});
  const frameIsNewer = (current, candidate, latest) => vm.runInContext(
    `frameIsNewer(${JSON.stringify(current)}, ${JSON.stringify(candidate)}, ${latest})`,
    browser.context,
  );
  const onScreen = {streamId: "a", sequence: 5};
  assert.equal(frameIsNewer(onScreen, {streamId: "a", sequence: 4, generation: 9}, 9), false);
  assert.equal(frameIsNewer(onScreen, {streamId: "a", sequence: 5, generation: 9}, 9), false);
  assert.equal(frameIsNewer(onScreen, {streamId: "a", sequence: 6, generation: 1}, 9), true);
  assert.equal(frameIsNewer(onScreen, {streamId: "b", sequence: 1, generation: 9}, 9), true);
  assert.equal(frameIsNewer(onScreen, {streamId: "b", sequence: 99, generation: 8}, 9), false);
  assert.equal(frameIsNewer({digest: "entry"}, {streamId: "a", sequence: 1, generation: 3}, 3), true);
  assert.equal(frameIsNewer({digest: "entry"}, {streamId: "a", sequence: 1, generation: 2}, 3), false);
});

test("a response older than the frame on screen is dropped and not acknowledged", async () => {
  const browser = await startBrowser({
    entry: "standby",
    frames: [{fixture: "standby", sequence: 7}, {fixture: "location-signage", sequence: 6}],
  });
  const committed = browser.document.querySelector("main");
  browser.invalidate();
  await browser.flush();
  assert.equal(browser.frameRequests, 2);
  assertSameNode(browser.document.querySelector("main"), committed);
  assert.equal(committed.getAttribute("data-frame-sequence"), "7");
  assert.equal(browser.acknowledgments.length, 1);
});

test("three triggers during one request cause exactly one further request", async () => {
  const browser = await startBrowser({
    entry: "standby",
    frames: [
      {fixture: "standby"},
      {fixture: "location-signage", deferred: true},
      {fixture: "location-signage", digest: "third"},
    ],
  });
  browser.invalidate();
  await browser.flush();
  assert.equal(browser.frameRequests, 2);
  browser.invalidate();
  browser.invalidate();
  browser.invalidate();
  await browser.flush();
  assert.equal(browser.frameRequests, 2);

  browser.release();
  await browser.flush();
  assert.equal(browser.frameRequests, 3);
  await browser.advance(5000);
  assert.equal(browser.frameRequests, 3);
  assert.equal(browser.document.querySelector("main").getAttribute("data-frame-digest"), "third");
});

test("a boundary trigger during a failing periodic request is served by the backoff retry", async () => {
  const boundary = fixtureStart + 10200;
  const browser = await startBrowser({
    entry: "standby",
    frames: [
      {fixture: "standby", nextRefreshAt: iso(boundary)},
      {fail: true, deferred: true},
      {fixture: "location-signage"},
    ],
  });
  await browser.advance(10000);
  assert.equal(browser.frameRequests, 2);
  // The boundary timer fires while the periodic request is still in flight.
  await browser.advance(575);
  assert.equal(browser.frameRequests, 2);
  browser.release();
  await browser.flush();
  assert.equal(browser.frameRequests, 2);
  assertSameNode(browser.document.querySelector("main"), browser.entryMain);

  await browser.advance(500);
  assert.equal(browser.frameRequests, 3);
  assertOtherNode(browser.document.querySelector("main"), browser.entryMain);
});

test("a version mismatch during a request drops the pending request", async () => {
  const browser = await startBrowser({
    entry: "standby",
    frames: [
      {fixture: "standby"},
      {fixture: "location-signage", markupVersion: "beamers.display.markup.v2", deferred: true},
    ],
    preflight: {hang: true},
  });
  browser.invalidate();
  await browser.flush();
  browser.invalidate();
  browser.release();
  await browser.flush();
  assert.equal(browser.entryRequests, 1);
  assert.equal(browser.frameRequests, 2);
  assert.equal(browser.indicator.dataset.connection, "incompatible");
  assertSameNode(browser.document.querySelector("main"), browser.entryMain);
});

test("an equivalent frame keeps main and the rotation deadline and acknowledges the new proof", async () => {
  const browser = await startBrowser({
    entry: "event-overview",
    frames: [{fixture: "event-overview"}],
  });
  const main = browser.document.querySelector("main");
  const pages = main.querySelectorAll("article[data-rotation-page]");
  await browser.advance(10000);
  assert.equal(browser.frameRequests, 2);
  browser.setFrames([{fixture: "event-overview", position: 4}]);
  browser.invalidate({stream_position: 4});
  await browser.flush();
  assertSameNode(browser.document.querySelector("main"), main);
  assert.equal(main.getAttribute("data-stream-position"), "4");
  assert.equal(main.getAttribute("data-frame-sequence"), "3");
  assert.deepEqual(
    browser.acknowledgments.map((body) => body.acknowledgment_proof),
    ["proof-1", "proof-2", "proof-3"],
  );

  await browser.advance(4999);
  assert.equal(pages[0].hidden, false);
  await browser.advance(1);
  assert.equal(pages[0].hidden, true);
  assert.equal(pages[1].hidden, false);
});

test("a changed frame keeps the rotation page and its remaining time", async () => {
  const thirty = withRotationSeconds(fixture("event-overview").main, 30);
  const browser = await startBrowser({
    entry: "standby",
    frames: [{fixture: "event-overview", main: thirty}],
  });
  await browser.advance(9000);
  browser.setFrames([
    {fixture: "event-overview", main: thirty.replace("Beamers Conference", "Beamers Summit"), digest: "theme"},
  ]);
  browser.invalidate();
  await browser.flush();
  const main = browser.document.querySelector("main");
  assert.match(main.textContent, /Beamers Summit/);
  assert.equal(browser.acknowledgments.at(-1).acknowledgment_proof, "proof-2");
  const pages = main.querySelectorAll("article[data-rotation-page]");
  assert.deepEqual(pages.map((page) => page.hidden), [false, true, true]);

  await browser.advance(20999);
  assert.equal(pages[0].hidden, false);
  await browser.advance(1);
  assert.deepEqual(pages.map((page) => page.hidden), [true, false, true]);
});

test("a new frame that shows the first page keeps the page that is on screen", async () => {
  const markup = withRotationSeconds(fixture("event-overview").main, 30);
  const browser = await startBrowser({
    entry: "standby",
    frames: [{fixture: "event-overview", main: markup}],
  });
  await browser.advance(30000);
  const before = browser.document.querySelector("main").querySelectorAll("article[data-rotation-page]");
  assert.deepEqual(before.map((page) => page.hidden), [true, false, true]);

  browser.setFrames([{fixture: "event-overview", main: showRotationPage(markup, "41"), digest: "changed"}]);
  browser.invalidate();
  await browser.flush();
  const pages = browser.document.querySelector("main").querySelectorAll("article[data-rotation-page]");
  assertOtherNode(pages[0], before[0]);
  assert.deepEqual(pages.map((page) => page.hidden), [true, false, true]);
});

test("a longer rotation interval keeps the nearer deadline", async () => {
  const markup = fixture("event-overview").main;
  const browser = await startBrowser({
    entry: "standby",
    frames: [{fixture: "event-overview", main: withRotationSeconds(markup, 30)}],
  });
  await browser.advance(20000);
  browser.setFrames([{fixture: "event-overview", main: withRotationSeconds(markup, 60), digest: "sixty"}]);
  browser.invalidate();
  await browser.flush();
  await browser.advance(1000);
  browser.setFrames([{
    fixture: "event-overview",
    main: withRotationSeconds(markup, 60).replace("Beamers", "Beamer"),
    digest: "again",
  }]);
  browser.invalidate();
  await browser.flush();
  const pages = browser.document.querySelector("main").querySelectorAll("article[data-rotation-page]");
  assert.equal(browser.document.querySelector("main").getAttribute("data-frame-digest"), "again");
  await browser.advance(8999);
  assert.equal(pages[0].hidden, false);
  await browser.advance(1);
  assert.equal(pages[0].hidden, true);
  assert.equal(pages[1].hidden, false);
});

test("a rotation interval beyond the timer limit never turns the page early", async () => {
  // 30 days is longer than the largest browser timer delay. The frame has
  // only the rotation, so no other bound element schedules updates.
  const interval = 30 * 24 * 60 * 60 * 1000;
  const main = '<main class="display-view">' +
    `<section data-widget="rotation" data-rotation-seconds="${interval / 1000}">` +
    '<article data-rotation-page data-rotation-key="first">First</article>' +
    '<article data-rotation-page data-rotation-key="second">Second</article>' +
    "</section></main>";
  const browser = await startBrowser({
    entry: "standby",
    frames: [{fixture: "standby", main, digest: "distant"}],
  });
  const pages = browser.document.querySelector("main").querySelectorAll("article[data-rotation-page]");
  assert.equal(pages[0].hidden, false);
  assert.ok(browser.timerDelays().every((delay) => delay <= maximumTimerDelay));
  await browser.advance(1000);
  assert.equal(pages[1].hidden, true);

  // A request that never ends stops the periodic refresh, so the test can
  // pass the timer cap. The capped timer waits for the rest.
  browser.setFrames([{deferred: true}]);
  browser.invalidate();
  await browser.flush();
  await browser.advance(maximumTimerDelay);
  assert.equal(pages[0].hidden, false);
  assert.equal(pages[1].hidden, true);
  await browser.advance(interval - maximumTimerDelay - 1000);
  assert.equal(pages[0].hidden, true);
  assert.equal(pages[1].hidden, false);
});

test("an Override removes the rotation, and the View restarts at the first page", async () => {
  const markup = withRotationSeconds(fixture("event-overview").main, 30);
  const browser = await startBrowser({
    entry: "standby",
    frames: [{fixture: "event-overview", main: markup}],
  });
  await browser.advance(30000);
  browser.setFrames([{fixture: "technical-difficulties"}]);
  browser.invalidate();
  await browser.flush();
  assert.equal(browser.document.querySelector("main").getAttribute("data-override-kind"), "TechnicalDifficulties");
  browser.setFrames([{fixture: "event-overview", main: markup, digest: "after"}]);
  browser.invalidate();
  await browser.flush();
  const pages = browser.document.querySelector("main").querySelectorAll("article[data-rotation-page]");
  assert.deepEqual(pages.map((page) => page.hidden), [false, true, true]);
});

test("install replaces main and the overlays in one step", async () => {
  const browser = await startBrowser({
    entry: "location-signage",
    frames: [{fixture: "location-signage"}, {fixture: "overlays"}, {fixture: "location-signage", digest: "clear"}],
  });
  const observed = [];
  browser.onReplace = () => {
    queueMicrotask(() => observed.push(browser.overlayTexts()));
  };
  browser.invalidate();
  await browser.flush();
  assert.deepEqual(observed, [["Stage message:Wrap up", "Urgent Notice:Lunch moved"]]);
  browser.invalidate();
  await browser.flush();
  assert.deepEqual(observed.at(-1), []);
  assert.deepEqual(browser.overlayTexts(), []);
});

test("a frame that does not parse keeps both parts and reports instability", async () => {
  const browser = await startBrowser({
    entry: "standby",
    frames: [
      {fixture: "overlays"},
      {fixture: "location-signage", main: "<main></main><main></main>", digest: "broken"},
      {fixture: "location-signage", digest: "valid"},
    ],
  });
  browser.eventSources[0].emit("open");
  const committed = browser.document.querySelector("main");
  const overlays = browser.overlayTexts();
  assert.equal(overlays.length, 2);

  browser.invalidate();
  await browser.flush();
  assertSameNode(browser.document.querySelector("main"), committed);
  assert.deepEqual(browser.overlayTexts(), overlays);
  assert.equal(browser.acknowledgments.at(-1).renderer_unstable, true);
  assert.equal(browser.acknowledgments.at(-1).acknowledgment_proof, "proof-1");
  assert.equal(browser.indicator.dataset.connection, "disconnected");
  assert.equal(browser.indicator.textContent, "Display update failed. Retrying…");
  // Stream events do not hide the failure.
  browser.eventSources[0].emit("open");
  assert.equal(browser.indicator.textContent, "Display update failed. Retrying…");

  await browser.advance(500);
  assertOtherNode(browser.document.querySelector("main"), committed);
  assert.deepEqual(browser.overlayTexts(), []);
  assert.equal(browser.indicator.dataset.connection, "connected");
  assert.equal(browser.acknowledgments.at(-1).renderer_unstable, false);
  // The valid frame ends the failure, so a later stream error shows again.
  browser.eventSources.at(-1).emit("error");
  assert.equal(browser.indicator.textContent, "Connection lost. Reconnecting…");
});

test("a renderer failure before the first frame sends no acknowledgment", async () => {
  const browser = await startBrowser({
    entry: "standby",
    frames: [{fixture: "standby", main: "<p>not a frame</p>", digest: "broken"}],
  });
  assertSameNode(browser.document.querySelector("main"), browser.entryMain);
  assert.equal(browser.indicator.textContent, "Display update failed. Retrying…");
  assert.equal(browser.acknowledgments.length, 0);
});

test("three renderer failures start one controlled reload", async () => {
  const broken = {fixture: "standby", overlays: "<aside>loose</aside>", digest: "broken"};
  const browser = await startBrowser({
    entry: "standby",
    frames: [{fixture: "standby"}, broken],
    preflight: {asset: "asset-current"},
  });
  browser.invalidate();
  await browser.flush();
  await browser.advance(500);
  assert.equal(browser.entryRequests, 0);
  await browser.advance(1000);
  assert.equal(browser.entryRequests, 1);
  assert.equal(browser.reloads, 1);
});

test("the client binds exactly the attributes of the binding contract", async () => {
  const browser = await startBrowser({frames: [{fail: true}]});
  const version = vm.runInContext("bindingContractVersion", browser.context);
  assert.equal(version, markupVersion);
  const rows = fs.readFileSync(
    new URL(`./testdata/binding-contract/${version}.txt`, `file://${__filename}`),
    "utf8",
  ).split("\n")
    .map((line) => line.trim())
    .filter((line) => line !== "" && !line.startsWith("#"))
    .map((line) => {
      const [selector, ...fields] = line.split(/\s+/);
      return {
        selector,
        attributes: Object.fromEntries(fields.map((field) => {
          const separator = field.indexOf("=");
          return [field.slice(0, separator), field.slice(separator + 1)];
        })),
      };
    });
  const bound = JSON.parse(JSON.stringify(vm.runInContext("bindingContract", browser.context)));
  assert.deepEqual(bound, rows);

  const contractAttributes = new Set();
  for (const row of rows) {
    for (const name of Object.keys(row.attributes)) {
      contractAttributes.add(name);
    }
    for (const match of row.selector.matchAll(/\[(data-[a-z-]+)/g)) {
      contractAttributes.add(match[1]);
    }
  }
  // The client also reads the versions of its document and the overlay roots,
  // and it writes the frame identity, the Stage Timer state, the connection
  // and the acknowledgment state. It binds no other attribute.
  const allowed = new Set([
    ...contractAttributes,
    "data-protocol-version", "data-asset-version", "data-markup-version", "data-server-time",
    "data-stage-message", "data-urgent-notice",
    "data-stream-id", "data-stream-position", "data-frame-sequence", "data-frame-digest",
    "data-timer-emphasis", "data-timer-overtime", "data-connection", "data-acknowledgment",
  ]);
  const used = new Set(clientSource.match(/data-[a-z][a-z-]*/g));
  for (const match of clientSource.matchAll(/dataset\.([a-zA-Z]+)/g)) {
    used.add(`data-${match[1].replace(/[A-Z]/g, (letter) => `-${letter.toLowerCase()}`)}`);
  }
  for (const name of used) {
    assert.ok(allowed.has(name), `client.js uses ${name}, which the binding contract does not name`);
  }
  for (const name of contractAttributes) {
    assert.ok(used.has(name), `client.js does not bind ${name}`);
  }
});

for (const [name, change] of [
  ["missing", (markup) => markup.replace(/ data-timer-anchor="[^"]*"/, "")],
  ["renamed", (markup) => markup.replace("data-time-zone=", "data-timezone=")],
]) {
  test(`a frame with a ${name} bind attribute is a renderer failure, not an install`, async () => {
    const changed = change(fixture("crew-overview").main);
    assert.notEqual(changed, fixture("crew-overview").main);
    const browser = await startBrowser({
      entry: "standby",
      frames: [{fixture: "standby"}, {fixture: "crew-overview", main: changed}],
    });
    browser.invalidate();
    await browser.flush();
    assertSameNode(browser.document.querySelector("main"), browser.entryMain);
    assert.equal(browser.acknowledgments.at(-1).renderer_unstable, true);
    assert.equal(browser.indicator.textContent, "Display update failed. Retrying…");
  });
}

test("three refused acknowledgments mark the Display, and an accepted one clears it", async () => {
  const browser = await startBrowser({
    entry: "standby",
    frames: [{fixture: "standby"}],
    acknowledgmentStatuses: [409, 400, 409, 204],
  });
  assert.equal(browser.html.dataset.acknowledgment, undefined);
  browser.invalidate();
  await browser.flush();
  assert.equal(browser.html.dataset.acknowledgment, undefined);
  browser.invalidate();
  await browser.flush();
  assert.equal(browser.html.dataset.acknowledgment, "failing");
  assert.equal(browser.frameRequests, 3);
  browser.invalidate();
  await browser.flush();
  assert.equal(browser.html.dataset.acknowledgment, "ok");
});

test("a frame with another markup version is not installed and reloads once", async () => {
  const storage = new Map();
  const next = {fixture: "location-signage", markupVersion: "beamers.display.markup.v2"};
  const browser = await startBrowser({
    entry: "standby",
    frames: [next],
    preflight: {asset: "asset-current", markup: "beamers.display.markup.v2"},
    storage,
  });
  assertSameNode(browser.document.querySelector("main"), browser.entryMain);
  assert.equal(browser.acknowledgments.length, 0);
  assert.equal(browser.entryRequests, 1);
  assert.equal(browser.reloads, 1);
  assert.equal(browser.preflightHeaders[0]["X-Beamers-Display-Preflight"], "1");

  // The reloaded page meets the same mismatch within the window.
  const reloaded = await startBrowser({
    entry: "standby",
    frames: [next],
    preflight: {asset: "asset-current", markup: "beamers.display.markup.v2"},
    storage,
  });
  assert.equal(reloaded.entryRequests, 1);
  assert.equal(reloaded.reloads, 0);
  assert.equal(reloaded.indicator.dataset.connection, "disconnected");

  // Another version pair reloads again.
  const later = await startBrowser({
    entry: "standby",
    frames: [{fixture: "location-signage", markupVersion: "beamers.display.markup.v3"}],
    preflight: {asset: "asset-current", markup: "beamers.display.markup.v3"},
    storage,
  });
  assert.equal(later.reloads, 1);
});

test("a preflight that names another markup version does not reload", async () => {
  const browser = await startBrowser({
    entry: "standby",
    frames: [{fixture: "location-signage", markupVersion: "beamers.display.markup.v2"}],
    preflight: {asset: "asset-current", markup: markupVersion},
  });
  assert.equal(browser.entryRequests, 1);
  assert.equal(browser.reloads, 0);
  assert.equal(browser.indicator.dataset.connection, "disconnected");
});

test("an invalidation with another markup version starts the controlled reload", async () => {
  const browser = await startBrowser({
    entry: "standby",
    frames: [{fixture: "standby"}],
    preflight: {asset: "asset-current", markup: "beamers.display.markup.v2"},
  });
  browser.invalidate({markup_version: "beamers.display.markup.v2"});
  await browser.flush();
  assert.equal(browser.frameRequests, 1);
  assert.equal(browser.entryRequests, 1);
  assert.equal(browser.reloads, 1);
});

test("a preflight that never answers is aborted after five seconds and retried", async () => {
  const browser = await startBrowser({
    entry: "standby",
    frames: [{fixture: "location-signage", assetVersion: "asset-next"}],
    preflight: {hang: true},
  });
  assert.equal(browser.entryRequests, 1);
  assert.equal(browser.indicator.dataset.connection, "incompatible");
  await browser.advance(4999);
  assert.equal(browser.indicator.dataset.connection, "incompatible");
  await browser.advance(1);
  assert.equal(browser.preflightAborts, 1);
  assert.equal(browser.indicator.dataset.connection, "disconnected");
  await browser.advance(500);
  assert.equal(browser.frameRequests, 2);
  assert.equal(browser.entryRequests, 2);
  assert.equal(browser.reloads, 0);
});

test("the client requests a frame at the boundary while the stream is open and silent", async () => {
  const boundary = fixtureStart + 60000;
  const browser = await startBrowser({
    entry: "standby",
    frames: [{fixture: "location-signage", nextRefreshAt: iso(boundary)}],
    refreshFrames: false,
  });
  browser.eventSources[0].emit("open");
  browser.setFrames([{fixture: "overlays", digest: "after"}]);
  const requestsBefore = browser.frameRequests;
  // A margin of 250 ms and half of the 250 ms jitter window.
  await browser.advance(60374);
  assert.equal(browser.frameRequests - requestsBefore, 0);
  await browser.advance(1);
  assert.equal(browser.frameRequests - requestsBefore, 1);
  assert.equal(browser.document.querySelector("main").getAttribute("data-frame-digest"), "after");
  assert.equal(browser.acknowledgments.at(-1).acknowledgment_proof, browser.lastProof());
});

test("the boundary request runs from the synchronized clock without the stream", async () => {
  const boundary = fixtureStart + 30000;
  const browser = await startBrowser({
    entry: "standby",
    frames: [{fixture: "location-signage", nextRefreshAt: iso(boundary)}],
    refreshFrames: false,
  });
  browser.setFrames([{fail: true}]);
  browser.eventSources[0].emit("error");
  // Recovery fails until the boundary. The browser wall clock jumps, which
  // must not move the boundary.
  browser.now += 3600000;
  await browser.advance(29000);
  browser.setFrames([{fixture: "overlays", digest: "after"}]);
  await browser.advance(1374);
  assert.notEqual(browser.document.querySelector("main").getAttribute("data-frame-digest"), "after");
  await browser.advance(1);
  assert.equal(browser.document.querySelector("main").getAttribute("data-frame-digest"), "after");
  assert.equal(browser.requestTimes.at(-1), 30375);
});

test("the stream failing 400 ms before the deadline does not delay the boundary request", async () => {
  const boundary = fixtureStart + 20000;
  const browser = await startBrowser({
    entry: "standby",
    frames: [{fixture: "location-signage", nextRefreshAt: iso(boundary)}],
    refreshFrames: false,
  });
  browser.eventSources[0].emit("open");
  // Failed requests grow the recovery backoff to several seconds.
  await browser.advance(10000);
  browser.setFrames([{fail: true}]);
  browser.invalidate();
  await browser.advance(7500);
  assert.deepEqual(browser.requestTimes, [0, 10000, 10500, 11500, 13500, 17500]);
  await browser.advance(2100);
  browser.eventSources[0].emit("error");
  assert.ok(browser.timerDelays().every((delay) => delay !== 500));
  browser.setFrames([{fixture: "overlays", digest: "after"}]);
  await browser.advance(775);
  assert.equal(browser.requestTimes.at(-1), 20375);
  assert.equal(browser.document.querySelector("main").getAttribute("data-frame-digest"), "after");
});

test("a response past its own next refresh is not installed and asks again with a skew guard", async () => {
  const past = iso(fixtureStart - 1000);
  const browser = await startBrowser({
    entry: "standby",
    frames: [{fixture: "standby"}],
  });
  browser.setFrames([{fixture: "location-signage", nextRefreshAt: past}]);
  browser.invalidate();
  await browser.flush();
  assertSameNode(browser.document.querySelector("main"), browser.entryMain);
  assert.equal(browser.acknowledgments.length, 1);
  assert.equal(browser.frameRequests, 2);
  await browser.advance(249);
  assert.equal(browser.frameRequests, 2);
  await browser.advance(1);
  assert.equal(browser.frameRequests, 3);
  await browser.advance(499);
  assert.equal(browser.frameRequests, 3);
  await browser.advance(1);
  assert.equal(browser.frameRequests, 4);
  assert.equal(browser.acknowledgments.length, 1);

  browser.setFrames([{fixture: "location-signage"}]);
  await browser.advance(1000);
  assertOtherNode(browser.document.querySelector("main"), browser.entryMain);
  assert.equal(browser.acknowledgments.length, 2);
});

test("an expired response after a fired boundary waits for the skew guard", async () => {
  // Every answer names the same boundary. After the boundary it is expired.
  const boundary = iso(fixtureStart + 55000);
  const browser = await startBrowser({
    entry: "standby",
    frames: [{fixture: "standby", nextRefreshAt: boundary}],
  });
  await browser.advance(55375);
  const fired = browser.frameRequests;
  assert.equal(browser.requestTimes.at(-1), 55375);
  await browser.advance(249);
  assert.equal(browser.frameRequests, fired);
  await browser.advance(1);
  assert.equal(browser.frameRequests, fired + 1);
  await browser.advance(499);
  assert.equal(browser.frameRequests, fired + 1);
  await browser.advance(1);
  assert.equal(browser.frameRequests, fired + 2);
});

test("a malformed response after a fired boundary waits for the retry backoff", async () => {
  const browser = await startBrowser({
    entry: "standby",
    frames: [{fixture: "standby", nextRefreshAt: iso(fixtureStart + 55000)}],
  });
  await browser.advance(55000);
  browser.setFrames([{
    fixture: "standby", digest: "malformed", main: "<div>no main</div>",
    nextRefreshAt: iso(fixtureStart + 120000),
  }]);
  await browser.advance(375);
  const fired = browser.frameRequests;
  assert.equal(browser.requestTimes.at(-1), 55375);
  await browser.advance(499);
  assert.equal(browser.frameRequests, fired);
  await browser.advance(1);
  assert.equal(browser.frameRequests, fired + 1);
  assert.equal(browser.requestTimes.at(-1), 55875);
});

test("a distant Forecast End never overflows the boundary timer", async () => {
  const distant = fixtureStart + (30 * 24 * 60 * 60 * 1000);
  const browser = await startBrowser({
    entry: "standby",
    frames: [{fixture: "standby", nextRefreshAt: iso(distant)}],
  });
  assert.ok(browser.timerDelays().every((delay) => delay <= maximumTimerDelay));
  await browser.advance(1000);
  assert.equal(browser.frameRequests, 1);

  // A request that never ends stops the periodic refresh, so the test can
  // pass the timer cap. The capped timer checks the deadline again.
  browser.setFrames([{deferred: true}]);
  browser.invalidate();
  await browser.flush();
  await browser.advance(maximumTimerDelay);
  const remaining = distant - browser.now;
  assert.ok(browser.timerDelays().some((delay) => delay > remaining && delay <= remaining + 1000));
});

test("the margin and the jitter after a boundary never exceed one second", async () => {
  const boundary = fixtureStart + 60000;
  const browser = await startBrowser({
    entry: "standby",
    // A slow first sample leaves a clock uncertainty of 1.5 s.
    frames: [{fixture: "location-signage", nextRefreshAt: iso(boundary), delay: 3000}],
    random: 0.999,
    refreshFrames: false,
  });
  assert.equal(browser.frameRequests, 3);
  assert.equal(browser.acknowledgments.at(-1).clock_uncertainty_milliseconds, 1500);
  browser.setFrames([{fixture: "overlays", digest: "after"}]);
  const requestsBefore = browser.frameRequests;
  const untilBoundary = boundary - vm.runInContext("estimatedServerNow()", browser.context);
  await browser.advance(untilBoundary + 999);
  assert.equal(browser.frameRequests - requestsBefore, 0);
  await browser.advance(1);
  assert.equal(browser.frameRequests - requestsBefore, 1);
});

test("disconnected operation keeps the frame, its clocks, timers and rotation", async () => {
  const start = fixtureStart;
  const markup = fixture("crew-overview").main
    .replace(/data-timer-anchor="[^"]*"/, `data-timer-anchor="${iso(start + 30000)}"`)
    .replace(/data-threshold-at="[^"]*" data-threshold-emphasis="attention"/,
      `data-threshold-at="${iso(start + 10000)}" data-threshold-emphasis="attention"`)
    .replace(/data-threshold-at="[^"]*" data-threshold-emphasis="urgent"/,
      `data-threshold-at="${iso(start + 20000)}" data-threshold-emphasis="urgent"`);
  const browser = await startBrowser({
    entry: "standby",
    frames: [{fixture: "crew-overview", main: markup, nextRefreshAt: iso(start + 25000)}],
  });
  const main = browser.document.querySelector("main");
  const region = main.querySelector("section[data-widget=stage-timer]");
  const timer = main.querySelector("time[data-stage-timer-clock]");
  const clock = main.querySelector("time[data-display-clock]");
  const pages = main.querySelectorAll("article[data-rotation-page]");
  assert.equal(timer.textContent, "00:30");
  assert.equal(region.getAttribute("data-timer-emphasis"), "normal");
  const acknowledged = browser.acknowledgments.length;

  browser.setFrames([{fail: true}]);
  browser.eventSources[0].emit("error");
  await browser.advance(10000);
  assert.equal(region.getAttribute("data-timer-emphasis"), "attention");
  assert.equal(main.querySelector("p[data-timer-emphasis-label]").textContent, "Attention");
  await browser.advance(10000);
  assert.equal(region.getAttribute("data-timer-emphasis"), "urgent");
  assert.equal(pages[1].hidden, false);
  await browser.advance(11000);
  assert.equal(region.getAttribute("data-timer-overtime"), "true");
  assert.equal(main.querySelector("p[data-timer-direction]").textContent, "Overtime");
  assert.equal(timer.textContent, "+00:01");
  await browser.advance(30000);
  assert.equal(clock.textContent, "11:31");
  assertSameNode(browser.document.querySelector("main"), main);
  assert.equal(browser.indicator.dataset.connection, "disconnected");
  assert.equal(browser.acknowledgments.length, acknowledged);

  browser.setFrames([{fixture: "location-signage"}]);
  await browser.advance(15000);
  assertOtherNode(browser.document.querySelector("main"), main);
  assert.equal(browser.acknowledgments.length, acknowledged + 1);
});

// Lanes in one Location share it, so during an overrun two Sessions there
// are Live. The frame holds one Stage Timer section for each, and the client
// binds each section on its own: its own clock and its own emphasis.
test("each Live Session in the Location gets its own Stage Timer", async () => {
  const browser = await startBrowser({entry: "standby", frames: [{fixture: "stage-timer-two-live"}]});
  const main = browser.document.querySelector("main");
  const sections = main.querySelectorAll("section[data-widget=stage-timer]");
  assert.deepEqual(sections.map((section) => section.getAttribute("data-session-id")), ["41", "45"]);
  const clocks = () => sections.map(
    (section) => section.querySelector("time[data-stage-timer-clock]").textContent,
  );
  const emphasis = () => sections.map((section) => section.getAttribute("data-timer-emphasis"));
  assert.deepEqual(clocks(), ["45:00", "20:00"]);
  assert.deepEqual(emphasis(), ["normal", "normal"]);

  // The second Session reaches its attention threshold at 09:45, and the
  // first one is then still far from its target.
  await browser.advance(15 * 60000);
  assert.deepEqual(clocks(), ["30:00", "05:00"]);
  assert.deepEqual(emphasis(), ["normal", "attention"]);
  assert.deepEqual(
    sections.map((section) => section.querySelector("p[data-timer-emphasis-label]").textContent),
    ["", "Attention"],
  );
});

test("each Stage Timer drops its notice and goes into overtime on its own", async () => {
  const browser = await startBrowser({entry: "standby", frames: [{fixture: "stage-timer-two-live"}]});
  const sections = browser.document.querySelector("main").querySelectorAll("section[data-widget=stage-timer]");
  const notices = () => sections.map(
    (section) => String(section.querySelector("p[data-timer-adjustment-notice]").hidden),
  );
  const overtime = () => sections.map((section) => section.getAttribute("data-timer-overtime"));
  const directions = () => sections.map(
    (section) => section.querySelector("p[data-timer-direction]").textContent,
  );
  const clocks = () => sections.map(
    (section) => section.querySelector("time[data-stage-timer-clock]").textContent,
  );
  assert.deepEqual(notices(), ["false", "false"]);

  // The notice of the first block expires at 09:30:03, and the notice of
  // the second block at 09:30:05.
  await browser.advance(3000);
  assert.deepEqual(notices(), ["true", "false"]);
  await browser.advance(2000);
  assert.deepEqual(notices(), ["true", "true"]);
  assert.deepEqual(overtime(), ["false", "false"]);

  // The target of the second block is 09:50, and the target of the first
  // block is 10:15.
  await browser.advance(20 * 60000);
  assert.deepEqual(overtime(), ["false", "true"]);
  assert.deepEqual(directions(), ["Remaining", "Overtime"]);
  assert.deepEqual(clocks(), ["24:55", "+00:05"]);
  await browser.advance(25 * 60000);
  assert.deepEqual(overtime(), ["true", "true"]);
  assert.deepEqual(directions(), ["Overtime", "Overtime"]);
});

test("Crew Overview binds a Stage Timer and a Now card for each Live Session", async () => {
  const browser = await startBrowser({entry: "standby", frames: [{fixture: "crew-overview-two-live"}]});
  const main = browser.document.querySelector("main");
  const sections = main.querySelectorAll("section[data-widget=stage-timer]");
  assert.deepEqual(
    sections.map((section) => section.querySelector("time[data-stage-timer-clock]").textContent),
    ["45:00", "20:00"],
  );
  const now = main.querySelectorAll("article[data-slot=now]");
  assert.deepEqual(now.map((card) => card.getAttribute("data-session-id")), ["41", "45"]);
  assert.deepEqual(
    now.map((card) => card.querySelector("div.display-progress").style.properties.get("--display-progress")),
    ["0.4", "0.3333333333333333"],
  );
});

test("one Live Session keeps one Stage Timer", async () => {
  const browser = await startBrowser({entry: "standby", frames: [{fixture: "stage-timer"}]});
  const main = browser.document.querySelector("main");
  const sections = main.querySelectorAll("section[data-widget=stage-timer]");
  assert.deepEqual(sections.map((section) => section.getAttribute("data-region")), ["timer"]);
  assert.equal(main.querySelectorAll("time[data-stage-timer-clock]").length, 1);
  assert.equal(sections[0].querySelector("time[data-stage-timer-clock]").textContent, "45:00");
});

test("a backward clock correction never repeats a countdown second", async () => {
  const anchor = Date.parse("2026-08-21T10:15:00.000Z");
  const browser = await startBrowser({
    entry: "standby",
    now: anchor - 60000,
    frames: [{fixture: "crew-overview"}],
  });
  const timer = browser.document.querySelector("main").querySelector("time[data-stage-timer-clock]");
  assert.equal(timer.textContent, "01:00");
  await browser.advance(100);
  browser.setFrames([{fixture: "crew-overview", serverSkew: -200}]);
  browser.invalidate();
  await browser.flush();
  const shown = [timer.textContent];
  for (let step = 0; step < 8; step++) {
    await browser.advance(250);
    shown.push(timer.textContent);
  }
  const seconds = shown.map((text) => Number(text.slice(0, 2)) * 60 + Number(text.slice(3)));
  for (let index = 1; index < seconds.length; index++) {
    assert.ok(seconds[index] <= seconds[index - 1], `countdown went back: ${shown.join(" ")}`);
  }
  assert.equal(shown[0], "01:00");
});

test("a backward clock correction never shows an earlier elapsed second", async () => {
  const anchor = Date.parse("2026-08-21T09:00:00.000Z");
  const browser = await startBrowser({
    entry: "standby",
    now: anchor + 60000,
    frames: [{fixture: "stage-timer-elapsed"}],
  });
  const timer = browser.document.querySelector("main").querySelector("time[data-stage-timer-clock]");
  assert.equal(timer.textContent, "01:00");
  await browser.advance(100);
  browser.setFrames([{fixture: "stage-timer-elapsed", serverSkew: -200}]);
  browser.invalidate();
  await browser.flush();
  assert.equal(timer.textContent, "01:00");
  await browser.advance(750);
  assert.equal(timer.textContent, "01:00");
  await browser.advance(500);
  assert.equal(timer.textContent, "01:01");
});

test("a backward correction of more than one second applies at once", async () => {
  const anchor = Date.parse("2026-08-21T09:00:00.000Z");
  const browser = await startBrowser({
    entry: "standby",
    now: anchor + 60000,
    frames: [{fixture: "stage-timer-elapsed"}],
  });
  const timer = browser.document.querySelector("main").querySelector("time[data-stage-timer-clock]");
  browser.setFrames([{fixture: "stage-timer-elapsed", serverSkew: -5000}]);
  browser.invalidate();
  await browser.flush();
  assert.equal(timer.textContent, "00:55");
});

test("initial clock synchronization retries a noisy sample", async () => {
  const browser = await startBrowser({
    entry: "standby",
    frames: [
      {fixture: "standby", delay: 600},
      {fixture: "standby", delay: 600},
      {fixture: "standby", delay: 100},
    ],
  });
  assert.equal(browser.frameRequests, 3);
  assert.equal(browser.acknowledgments.at(-1).clock_uncertainty_milliseconds, 50);
  assert.equal(browser.acknowledgments.at(-1).acknowledgment_proof, "proof-3");
});

test("clock synchronization keeps a good sample after a noisy refresh", async () => {
  const browser = await startBrowser({
    entry: "standby",
    frames: [{fixture: "standby", delay: 100}],
  });
  assert.equal(browser.acknowledgments.at(-1).clock_uncertainty_milliseconds, 50);
  const offset = browser.acknowledgments.at(-1).clock_offset_milliseconds;
  browser.setFrames([{fixture: "standby", delay: 2000, serverSkew: 5000}]);
  browser.invalidate();
  await browser.flush();
  assert.equal(browser.acknowledgments.length, 2);
  assert.equal(browser.acknowledgments.at(-1).clock_uncertainty_milliseconds, 50);
  assert.equal(browser.acknowledgments.at(-1).clock_offset_milliseconds, offset);
});

test("the Stage Timer ignores browser wall-clock jumps after synchronization", async () => {
  const browser = await startBrowser({entry: "standby", frames: [{fixture: "stage-timer"}]});
  const timer = browser.document.querySelector("main").querySelector("time[data-stage-timer-clock]");
  assert.equal(timer.textContent, "45:00");
  browser.now += 3600000;
  await browser.advance(1000);
  assert.equal(timer.textContent, "44:59");
});

test("the adjustment notice hides at its expiry", async () => {
  const browser = await startBrowser({entry: "standby", frames: [{fixture: "stage-timer"}]});
  const notice = browser.document.querySelector("main").querySelector("p[data-timer-adjustment-notice]");
  assert.equal(notice.hidden, false);
  await browser.advance(3000);
  assert.equal(notice.hidden, true);
});

test("the Timeline now-line follows the synchronized clock", async () => {
  const browser = await startBrowser({entry: "standby", frames: [{fixture: "timeline"}]});
  const line = browser.document.querySelector("main").querySelector("li.display-timeline-now");
  const first = line.style.properties.get("--display-offset");
  assert.ok(Number(first) > 0);
  await browser.advance(3600000);
  assert.ok(Number(line.style.properties.get("--display-offset")) > Number(first));
});

test("display styles preserve content changes while reducing motion", () => {
  const stylesheet = fs.readFileSync(
    new URL("./display.css", `file://${__filename}`),
    "utf8",
  );
  assert.match(stylesheet, /@media \(prefers-reduced-motion: reduce\)/);
  assert.match(stylesheet, /transition-duration: 0\.01ms/);
  assert.match(stylesheet, /@media \(min-aspect-ratio: 8\/5\)/);
  // The ranking that the templ applies to Now / Next has to be styled, or the
  // dataset marker is inert and both Sessions read as equally current.
  assert.match(stylesheet, /\[data-slot="now"\]/);
  assert.match(stylesheet, /\[data-slot="next"\]/);
});

test("display styles cover the type scale, lifecycle badges, and connection states", () => {
  const stylesheet = fs.readFileSync(
    new URL("./display.css", `file://${__filename}`),
    "utf8",
  );
  // The type scale has to reach the Stage Message and Urgent Notice overlay,
  // which both mount outside .display-view -- declaring it there alone would
  // leave those surfaces at the browser default.
  assert.match(stylesheet, /:root\s*\{[^}]*--display-text-body/);
  assert.match(stylesheet, /\.stage-message\s*\{[^}]*var\(--display-text-body\)/);
  assert.match(
    stylesheet,
    /\.urgent-notice-overlay\s*\{[^}]*var\(--display-text-lead\)/,
  );
  // Lifecycle badges use the theme's validated Live and Danger inks, and a
  // Canceled title is struck through wherever the badge appears.
  assert.match(stylesheet, /\.display-badge\[data-lifecycle="Live"\]/);
  assert.match(stylesheet, /\.display-badge\[data-lifecycle="Canceled"\]/);
  assert.match(stylesheet, /\[data-lifecycle="Canceled"\] h3/);
  // Stale and Disconnected cannot share a look, or a frozen panel passes as
  // live; a prolonged Disconnected outage also dims the frame. Reconnecting
  // -- the state a retry attempt occupies before recovery is confirmed --
  // carries the same outage treatment as Disconnected, or the frame would
  // brighten and un-badge on every retry even though nothing has recovered.
  assert.match(stylesheet, /html\[data-connection="stale"\] #display-connection/);
  assert.match(stylesheet, /html\[data-connection="disconnected"\][\s\S]{0,80}#display-connection/);
  assert.match(stylesheet, /html\[data-connection="reconnecting"\][\s\S]{0,80}#display-connection/);
  assert.match(stylesheet, /html\[data-connection="disconnected"\][\s\S]{0,80}\.display-view/);
  assert.match(stylesheet, /html\[data-connection="reconnecting"\][\s\S]{0,80}\.display-view/);
  // The connection pulse animates only the badge's outline, not its own
  // opacity: fading the fill would fade its text along with it and drop
  // below the Display contrast requirement for part of every cycle.
  assert.doesNotMatch(stylesheet, /@keyframes display-connection-pulse\s*\{\s*50%\s*\{\s*opacity/);
  // Lifecycle badges keep a system-color border under forced-colors, or the
  // authored fill/ink collapse leaves an unbounded, unreadable badge shape.
  assert.match(
    stylesheet,
    /@media \(forced-colors: active\)\s*\{\s*\.display-badge\s*\{[^}]*border/,
  );
  // Urgent gets a fill in addition to Attention's outline, so the two levels
  // do not rely on line style alone, but the outline stays on both as the
  // non-color cue.
  assert.match(stylesheet, /\[data-timer-emphasis="urgent"\][^}]*background/);
  assert.match(stylesheet, /\[data-timer-emphasis="attention"\][^}]*outline/);
  assert.match(stylesheet, /\[data-timer-emphasis="urgent"\][^}]*outline/);
});

test("Nebula backdrop mixes the Theme's surface color instead of a fixed navy", () => {
  const stylesheet = fs.readFileSync(
    new URL("./display.css", `file://${__filename}`),
    "utf8",
  );
  assert.match(
    stylesheet,
    /\.display-background-nebula\s*\{[^}]*color-mix\(in srgb, var\(--display-surface/,
  );
  assert.doesNotMatch(stylesheet, /#172755/);
});

// startBrowser runs client.js in a fake browser. Time, timers, fetch and the
// event stream are fakes, so each test is deterministic.
//
// options.entry names the fixture of the entry document. options.frames
// lists the answers to frame requests; the last one repeats. An answer is a
// frame built from a fixture, {fail: true}, {status, maintenance}, and any of
// them can be {deferred: true}, which waits for browser.release().
async function startBrowser(options = {}) {
  const timers = new Map();
  let nextTimerID = 0;
  const acknowledgments = [];
  const eventSources = [];
  const storage = options.storage ?? new Map();
  let frames = options.frames ?? [{fixture: options.entry ?? "standby"}];
  let frameIndex = 0;
  let releaseDeferred;
  let releaseBody;
  let releasePreflightAnswer;
  let releaseAcknowledgmentAnswer;

  const document = new FakeDocument();
  const html = document.documentElement;
  html.setAttribute("data-protocol-version", "beamers.display.v1");
  html.setAttribute("data-asset-version", "asset-current");
  html.setAttribute("data-markup-version", markupVersion);
  const entry = fixture(options.entry ?? "standby");
  const startTime = options.now ?? fixtureStart;
  html.setAttribute("data-server-time", iso(startTime));
  const body = document.body;
  for (const node of parseHTML(entry.main, document).childNodes) {
    body.append(node);
  }
  const entryMain = body.querySelector("main");
  entryMain.setAttribute("data-frame-digest", entry.digest);
  for (const node of parseHTML(entry.overlays, document).childNodes) {
    body.append(node);
  }
  const indicator = document.createElement("p");
  indicator.setAttribute("id", "display-connection");
  indicator.setAttribute("data-connection", "connecting");
  body.append(indicator);

  class EventSource {
    constructor(url) {
      this.url = url;
      this.listeners = new Map();
      this.closed = false;
      eventSources.push(this);
    }

    addEventListener(name, listener) {
      this.listeners.set(name, listener);
    }

    close() {
      this.closed = true;
    }

    emit(name, event = {}) {
      this.listeners.get(name)?.(event);
    }
  }

  const browser = {
    acknowledgments,
    context: undefined,
    document,
    entryMain,
    entryRequests: 0,
    eventSources,
    frameRequests: 0,
    html,
    indicator,
    monotonicNow: 0,
    now: startTime,
    onReplace: undefined,
    preflightAborts: 0,
    preflightHeaders: [],
    proofs: [],
    reloads: 0,
    requestTimes: [],
    timerDelays() {
      return [...timers.values()].map((timer) => timer.due - browser.monotonicNow);
    },
    setFrames(next) {
      frames = next;
      frameIndex = 0;
    },
    lastProof() {
      return browser.proofs.at(-1);
    },
    release() {
      const release = releaseDeferred;
      releaseDeferred = undefined;
      release?.();
    },
    releasePreflight() {
      const release = releasePreflightAnswer;
      releasePreflightAnswer = undefined;
      release?.();
    },
    releaseBody() {
      const release = releaseBody;
      releaseBody = undefined;
      release?.();
    },
    releaseAcknowledgment() {
      const release = releaseAcknowledgmentAnswer;
      releaseAcknowledgmentAnswer = undefined;
      release?.();
    },
    acknowledgmentsInFlight: 0,
    maximumAcknowledgmentsInFlight: 0,
    acknowledgmentAborts: 0,
    invalidate(fields = {}) {
      browser.eventSources.at(-1).emit("invalidate", {
        data: JSON.stringify({
          protocol_version: "beamers.display.v1",
          asset_version: "asset-current",
          markup_version: markupVersion,
          stream_id: "stream-1",
          stream_position: 2,
          ...fields,
        }),
      });
    },
    overlayTexts() {
      return [
        ...document.querySelectorAll("aside[data-stage-message]"),
        ...document.querySelectorAll("aside[data-urgent-notice]"),
      ].map((aside) => aside.textContent);
    },
    async flush() {
      for (let iteration = 0; iteration < 5; iteration++) {
        await new Promise((resolve) => setImmediate(resolve));
      }
    },
    // advance moves both clocks forward and runs each timer that falls due,
    // in order.
    async advance(milliseconds) {
      await browser.flush();
      const target = browser.monotonicNow + milliseconds;
      // A client that requests in a loop fails here instead of hanging.
      let budget = 100000;
      for (;;) {
        assert.ok(--budget > 0, "timers run in a loop");
        let found;
        for (const entryTimer of timers) {
          if (entryTimer[1].due <= target &&
              (!found || entryTimer[1].due < found[1].due)) {
            found = entryTimer;
          }
        }
        if (!found) {
          break;
        }
        const [id, timer] = found;
        timers.delete(id);
        const step = Math.max(0, timer.due - browser.monotonicNow);
        browser.now += step;
        browser.monotonicNow += step;
        timer.callback();
        await browser.flush();
      }
      browser.now += target - browser.monotonicNow;
      browser.monotonicNow = target;
      await browser.flush();
    },
  };
  document.onReplace = () => browser.onReplace?.();

  const NativeDate = Date;
  class BrowserDate extends NativeDate {
    constructor(...values) {
      if (values.length === 0) {
        super(browser.now);
      } else {
        super(...values);
      }
    }

    static now() {
      return browser.now;
    }

    static parse(value) {
      return NativeDate.parse(value);
    }
  }

  function headers(values) {
    return {
      get(name) {
        return values[name] ?? null;
      },
    };
  }

  function frameBody(spec, index) {
    const source = fixture(spec.fixture ?? "standby");
    const body = {
      protocol_version: "beamers.display.v1",
      asset_version: spec.assetVersion ?? "asset-current",
      markup_version: spec.markupVersion ?? markupVersion,
      frame: {
        stream_id: spec.streamId ?? "stream-1",
        sequence: spec.sequence ?? index,
        digest: spec.digest ?? source.digest,
        theme: {installation_revision: 1, event_revision: 1},
      },
      stream_id: spec.streamId ?? "stream-1",
      stream_position: spec.position ?? 1,
      server_time: iso(browser.now + (spec.serverSkew ?? 0)),
      main: spec.main ?? source.main,
      overlays: spec.overlays ?? source.overlays,
      acknowledgment_proof: `proof-${index}`,
    };
    if (spec.nextRefreshAt) {
      body.next_refresh_at = spec.nextRefreshAt;
    }
    return body;
  }

  function aborted(signal) {
    return new Promise((resolve, reject) => {
      signal.addEventListener("abort", () => reject(new Error("aborted")));
    });
  }

  async function fetch(url, request = {}) {
    if (url === "/display/frame") {
      browser.frameRequests++;
      browser.requestTimes.push(browser.monotonicNow);
      const spec = frames[Math.min(frameIndex, frames.length - 1)];
      frameIndex++;
      const index = browser.frameRequests;
      if (spec.deferred) {
        await new Promise((resolve) => {
          releaseDeferred = resolve;
        });
      }
      browser.now += spec.delay ?? 0;
      browser.monotonicNow += spec.delay ?? 0;
      if (spec.fail) {
        throw new Error("frame unavailable");
      }
      if (spec.status) {
        return {
          ok: false,
          status: spec.status,
          headers: headers({"X-Beamers-Maintenance": spec.maintenance}),
        };
      }
      const body = frameBody(spec, index);
      browser.proofs.push(body.acknowledgment_proof);
      return {
        ok: true,
        status: 200,
        headers: headers({}),
        async json() {
          // {bodyDeferred: true} holds the body until browser.releaseBody().
          if (spec.bodyDeferred) {
            await new Promise((resolve) => {
              releaseBody = resolve;
            });
          }
          return JSON.parse(JSON.stringify(body));
        },
      };
    }
    if (url === "/display/acknowledgment") {
      const parsed = JSON.parse(request.body);
      acknowledgments.push(parsed);
      // An answer is a status, or {status, maintenance, deferred, hang}.
      // {deferred: true} waits for browser.releaseAcknowledgment(), and
      // {hang: true} never answers and only ends by the abort signal.
      const statuses = options.acknowledgmentStatuses ?? [204];
      const answer = statuses[Math.min(acknowledgments.length - 1, statuses.length - 1)];
      const status = answer.status ?? answer;
      browser.acknowledgmentsInFlight++;
      browser.maximumAcknowledgmentsInFlight = Math.max(
        browser.maximumAcknowledgmentsInFlight, browser.acknowledgmentsInFlight,
      );
      try {
        if (answer.hang) {
          try {
            await aborted(request.signal);
          } catch (error) {
            browser.acknowledgmentAborts++;
            throw error;
          }
        }
        if (answer.deferred) {
          await new Promise((resolve) => {
            releaseAcknowledgmentAnswer = resolve;
          });
        }
      } finally {
        browser.acknowledgmentsInFlight--;
      }
      return {
        ok: status >= 200 && status < 300,
        status,
        headers: headers({"X-Beamers-Maintenance": answer.maintenance}),
      };
    }
    if (url === "/display") {
      browser.entryRequests++;
      browser.preflightHeaders.push(request.headers);
      const preflight = options.preflight ?? {};
      if (preflight.hang) {
        try {
          await aborted(request.signal);
        } catch (error) {
          browser.preflightAborts++;
          throw error;
        }
      }
      // {deferred: true} waits for browser.releasePreflight().
      if (preflight.deferred) {
        await new Promise((resolve) => {
          releasePreflightAnswer = resolve;
        });
      }
      if (preflight.maintenance) {
        return {ok: false, status: 503, headers: headers({"X-Beamers-Maintenance": preflight.maintenance})};
      }
      return {
        ok: true,
        status: 200,
        headers: headers({
          "X-Beamers-Display-Asset": preflight.asset ?? "asset-next",
          "X-Beamers-Display-Markup": preflight.markup ?? markupVersion,
        }),
      };
    }
    throw new Error(`unexpected fetch ${url}`);
  }

  const context = {
    AbortController,
    Array,
    Date: BrowserDate,
    EventSource,
    Intl,
    JSON,
    Map,
    Math: Object.assign(Object.create(Math), {random: () => options.random ?? 0.5}),
    Number,
    Object,
    performance: {
      now() {
        return browser.monotonicNow;
      },
    },
    URLSearchParams,
    clearTimeout(id) {
      timers.delete(id);
    },
    document,
    fetch,
    sessionStorage: {
      getItem(key) {
        return storage.get(key) ?? null;
      },
      setItem(key, value) {
        storage.set(key, value);
      },
    },
    setTimeout(callback, delay) {
      const id = ++nextTimerID;
      const effective = (delay ?? 0) > maximumTimerDelay ? 0 : Math.max(0, delay ?? 0);
      timers.set(id, {callback, due: browser.monotonicNow + effective});
      return id;
    },
    window: {
      location: {
        reload() {
          browser.reloads++;
        },
      },
    },
  };
  browser.context = vm.createContext(context);
  vm.runInContext(clientSource, browser.context, {filename: "client.js"});
  await browser.flush();
  if (options.refreshFrames === false) {
    // Boundary tests count requests from here, so the periodic refresh is
    // pushed out of the way.
    vm.runInContext("clearTimeout(refreshTimer); refreshTimer = -1;", browser.context);
  }
  return browser;
}

// A small DOM: elements, text, fragments, compound selectors, and an HTML
// parser for the markup that templ writes.

const voidElements = new Set([
  "area", "base", "br", "col", "embed", "hr", "img", "input", "link", "meta", "source", "track", "wbr",
]);

class FakeNode {
  constructor(nodeType, document) {
    this.nodeType = nodeType;
    this.ownerDocument = document;
    this.parentNode = null;
    this.childNodes = [];
  }

  get children() {
    return this.childNodes.filter((node) => node.nodeType === 1);
  }

  get textContent() {
    return this.childNodes.map((node) => node.textContent).join("");
  }

  set textContent(value) {
    for (const node of this.childNodes) {
      node.parentNode = null;
    }
    this.childNodes = [];
    if (String(value) !== "") {
      this.append(new FakeText(String(value), this.ownerDocument));
    }
  }

  append(...nodes) {
    for (const node of nodes) {
      node.parentNode?.removeChild(node);
      node.parentNode = this;
      this.childNodes.push(node);
    }
  }

  removeChild(node) {
    const index = this.childNodes.indexOf(node);
    if (index >= 0) {
      this.childNodes.splice(index, 1);
      node.parentNode = null;
    }
  }

  querySelectorAll(selector) {
    const matches = compileSelector(selector);
    const found = [];
    const walk = (node) => {
      for (const child of node.children) {
        if (matches(child)) {
          found.push(child);
        }
        walk(child);
      }
    };
    walk(this);
    return found;
  }

  querySelector(selector) {
    return this.querySelectorAll(selector)[0] ?? null;
  }
}

class FakeText extends FakeNode {
  constructor(text, document) {
    super(3, document);
    this.data = text;
  }

  get textContent() {
    return this.data;
  }

  set textContent(value) {
    this.data = String(value);
  }
}

class FakeElement extends FakeNode {
  constructor(tagName, document) {
    super(1, document);
    this.tagName = tagName.toUpperCase();
    this.attributes = new Map();
    this.style = {
      properties: new Map(),
      setProperty(name, value) {
        this.properties.set(name, String(value));
      },
    };
    this.dataset = new Proxy({}, {
      get: (_, name) => (typeof name === "string"
        ? this.getAttribute(datasetAttribute(name)) ?? undefined
        : undefined),
      set: (_, name, value) => {
        this.setAttribute(datasetAttribute(name), value);
        return true;
      },
    });
    if (this.tagName === "TEMPLATE") {
      this.content = new FakeNode(11, document);
    }
  }

  getAttribute(name) {
    return this.attributes.has(name) ? this.attributes.get(name) : null;
  }

  hasAttribute(name) {
    return this.attributes.has(name);
  }

  setAttribute(name, value) {
    this.attributes.set(name, String(value));
  }

  removeAttribute(name) {
    this.attributes.delete(name);
  }

  get hidden() {
    return this.hasAttribute("hidden");
  }

  set hidden(value) {
    if (value) {
      this.setAttribute("hidden", "");
    } else {
      this.removeAttribute("hidden");
    }
  }

  get dateTime() {
    return this.getAttribute("datetime") ?? "";
  }

  set dateTime(value) {
    this.setAttribute("datetime", value);
  }

  set innerHTML(markup) {
    this.content = parseHTML(markup, this.ownerDocument);
  }

  replaceWith(node) {
    const parent = this.parentNode;
    const index = parent.childNodes.indexOf(this);
    node.parentNode?.removeChild(node);
    parent.childNodes[index] = node;
    node.parentNode = parent;
    this.parentNode = null;
    this.ownerDocument.onReplace?.();
  }

  after(...nodes) {
    const parent = this.parentNode;
    let index = parent.childNodes.indexOf(this) + 1;
    for (const node of nodes) {
      node.parentNode?.removeChild(node);
      parent.childNodes.splice(index, 0, node);
      node.parentNode = parent;
      index++;
    }
  }

  remove() {
    this.parentNode?.removeChild(this);
  }
}

class FakeDocument {
  constructor() {
    this.documentElement = new FakeElement("html", this);
    this.body = new FakeElement("body", this);
    this.documentElement.append(this.body);
  }

  createElement(tagName) {
    return new FakeElement(tagName, this);
  }

  querySelector(selector) {
    return this.documentElement.querySelector(selector);
  }

  querySelectorAll(selector) {
    return this.documentElement.querySelectorAll(selector);
  }
}

function datasetAttribute(name) {
  return `data-${name.replace(/[A-Z]/g, (letter) => `-${letter.toLowerCase()}`)}`;
}

// compileSelector supports compound selectors: a tag, an ID, classes, and
// attribute conditions with an optional value.
function compileSelector(selector) {
  const pattern = /^([a-z0-9]*)((?:#[\w-]+|\.[\w-]+|\[[\w-]+(?:="?[^\]"]*"?)?\])*)$/;
  const parsed = selector.match(pattern);
  if (!parsed) {
    throw new Error(`unsupported selector ${selector}`);
  }
  const [, tag, rest] = parsed;
  const conditions = [...rest.matchAll(/#([\w-]+)|\.([\w-]+)|\[([\w-]+)(?:="?([^\]"]*)"?)?\]/g)];
  return (element) => {
    if (tag && element.tagName.toLowerCase() !== tag) {
      return false;
    }
    return conditions.every(([, id, className, attribute, value]) => {
      if (id) {
        return element.getAttribute("id") === id;
      }
      if (className) {
        return (element.getAttribute("class") ?? "").split(/\s+/).includes(className);
      }
      if (!element.hasAttribute(attribute)) {
        return false;
      }
      return value === undefined || element.getAttribute(attribute) === value;
    });
  };
}

function decodeEntities(text) {
  return text.replace(/&(#x[0-9a-f]+|#[0-9]+|amp|lt|gt|quot|apos);/gi, (_, entity) => {
    switch (entity.toLowerCase()) {
    case "amp": return "&";
    case "lt": return "<";
    case "gt": return ">";
    case "quot": return "\"";
    case "apos": return "'";
    default:
      return String.fromCodePoint(entity[1] === "x" || entity[1] === "X"
        ? Number.parseInt(entity.slice(2), 16)
        : Number.parseInt(entity.slice(1), 10));
    }
  });
}

// parseHTML parses the markup that templ writes: elements, double-quoted and
// bare attributes, text, entities, and void elements. It refuses markup that
// does not nest.
function parseHTML(markup, document) {
  const fragment = new FakeNode(11, document);
  const stack = [fragment];
  let index = 0;
  while (index < markup.length) {
    if (markup.startsWith("</", index)) {
      const end = markup.indexOf(">", index);
      const name = markup.slice(index + 2, end).trim().toUpperCase();
      const open = stack.pop();
      if (!open || open.tagName !== name) {
        throw new Error(`unexpected closing tag ${name}`);
      }
      index = end + 1;
      continue;
    }
    if (markup[index] === "<") {
      const tag = /<([a-zA-Z][a-zA-Z0-9]*)/y;
      tag.lastIndex = index;
      const name = tag.exec(markup)[1];
      const element = new FakeElement(name, document);
      let cursor = tag.lastIndex;
      const attribute = /\s+([^\s=/>]+)(?:="([^"]*)")?/y;
      for (;;) {
        attribute.lastIndex = cursor;
        const found = attribute.exec(markup);
        if (!found) {
          break;
        }
        element.setAttribute(found[1], decodeEntities(found[2] ?? ""));
        cursor = attribute.lastIndex;
      }
      while (markup[cursor] === " ") {
        cursor++;
      }
      const selfClosing = markup.startsWith("/>", cursor);
      if (!selfClosing && markup[cursor] !== ">") {
        throw new Error(`malformed tag ${name}`);
      }
      index = cursor + (selfClosing ? 2 : 1);
      stack.at(-1).append(element);
      if (!selfClosing && !voidElements.has(name.toLowerCase())) {
        stack.push(element);
      }
      continue;
    }
    const next = markup.indexOf("<", index);
    const end = next < 0 ? markup.length : next;
    stack.at(-1).append(new FakeText(decodeEntities(markup.slice(index, end)), document));
    index = end;
  }
  if (stack.length !== 1) {
    throw new Error("unclosed element");
  }
  return fragment;
}
