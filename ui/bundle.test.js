// Smoke test for the settings bundle with a minimal hook runtime; run with `node --test ui/bundle.test.js`.
const test = require("node:test");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const vm = require("node:vm");

function load() {
  const registered = {};
  const window = {
    registerKandevPlugin(id, plugin) {
      registered.id = id;
      registered.plugin = plugin;
    },
  };
  // Timers are captured, never run on their own, so tests drive polling explicitly.
  registered.timers = [];
  const sandbox = { window, AbortController, setTimeout: (fn) => registered.timers.push(fn), clearTimeout() {} };
  vm.runInNewContext(fs.readFileSync(path.join(__dirname, "bundle.js"), "utf8"), sandbox);
  return registered;
}

// Hooks keep state per component function across renders; effects run once per dependency change.
function runtime() {
  const states = new Map();
  let slots = [];
  let cursor = 0;
  let pending = [];
  const React = {
    useState(initial) {
      const i = cursor++;
      const own = slots;
      if (!(i in own)) own[i] = initial;
      return [own[i], (next) => (own[i] = typeof next === "function" ? next(own[i]) : next)];
    },
    useCallback(fn) {
      return fn;
    },
    useEffect(fn, deps) {
      const i = cursor++;
      const key = JSON.stringify(deps.map(String));
      if (slots[i] !== key) {
        slots[i] = key;
        pending.push(fn);
      }
    },
  };
  const jsx = (type, props, ...children) => ({ type, props: props || {}, children });
  return {
    React,
    jsx,
    render(component, props) {
      if (!states.has(component)) states.set(component, []);
      slots = states.get(component);
      cursor = 0;
      const tree = component(props);
      const effects = pending;
      pending = [];
      effects.forEach((fn) => fn());
      return tree;
    },
  };
}

function find(tree, type) {
  if (Array.isArray(tree)) return tree.map((child) => find(child, type)).find(Boolean) || null;
  if (!tree || typeof tree !== "object") return null;
  if (tree.type === type || (typeof tree.type === "function" && tree.type.name === type)) return tree;
  for (const child of tree.children || []) {
    const hit = find(child, type);
    if (hit) return hit;
  }
  return null;
}

const tick = () => new Promise((resolve) => setImmediate(resolve));
// Objects built inside the VM context have foreign prototypes; compare their JSON shape.
const plain = (value) => JSON.parse(JSON.stringify(value));

test("binds the routed workspace to a chosen bank through the native save bar", async () => {
  const { id, plugin } = load();
  assert.equal(id, "kandev-plugin-hindsight");
  const rt = runtime();
  const calls = [];
  let contributor;
  const enabled = [];
  const ui = {};
  for (const name of ["Alert", "Button", "Input", "Label", "Combobox", "IntegrationEnabledControl", "WorkspaceScopedSection"]) ui[name] = name;
  const host = {
    React: rt.React,
    jsx: rt.jsx,
    ui,
    i18n: { t: (key) => key, useTranslation: () => ({ t: (key) => key }) },
    useSettingsSaveContributor: (c) => (contributor = c),
    setIntegrationEnabled: (...args) => enabled.push(args),
    api: {
      invokeAction(key, input) {
        calls.push([key, input]);
        const binding = key === "banks.set" ? { bank: input.body.bank, enabled: input.body.enabled, exported: false } : null;
        return Promise.resolve({
          created: key === "banks.create" ? input.body.bank : undefined,
          binding,
          banks: [
            { id: "homelab", label: "Homelab", supported: true },
            { id: "project:x", label: "project:x", supported: false },
          ],
          truncated: false,
        });
      },
    },
  };
  let registration;
  plugin.initialize(
    {
      registerTranslations: (catalog) => assert.ok(catalog.en.bank),
      registerIntegrationSettings: (r) => (registration = r),
      registerComponent() {},
    },
    host,
  );
  assert.equal(registration.id, "hindsight");

  const section = registration.Component({ workspaceId: "ws-1" });
  assert.equal(section.type, "WorkspaceScopedSection");
  const element = section.props.children("ws-1");
  const render = () => rt.render(element.type, element.props);

  render();
  await tick();
  assert.deepEqual(plain(calls[0]), ["banks.get", { workspaceId: "ws-1" }]);
  let picker = find(render(), "Combobox");
  assert.deepEqual(
    plain(picker.props.options.map((o) => [o.value, o.disabled])),
    [
      ["homelab", false],
      ["project:x", true],
    ],
  );
  assert.equal(contributor.isDirty, false);

  picker.props.onValueChange("homelab");
  render();
  assert.equal(contributor.isDirty, true);
  await contributor.save(contributor.revision);
  await tick();
  assert.deepEqual(plain(calls[1]), ["banks.set", { workspaceId: "ws-1", body: { bank: "homelab", enabled: true } }]);
  const tree = render();
  assert.equal(contributor.isDirty, false);
  assert.ok(find(tree, "IntegrationEnabledControl"), "enable control appears once bound");
  assert.deepEqual(enabled.at(-1), ["hindsight", "ws-1", true]);

  const creator = find(tree, "CreateBank");
  const renderCreator = () => rt.render(creator.type, creator.props);
  find(renderCreator(), "Input").props.onChange({ target: { value: " homelab-memory " } });
  find(renderCreator(), "Button").props.onClick();
  await tick();
  assert.deepEqual(plain(calls.at(-1)), ["banks.create", { workspaceId: "ws-1", body: { bank: "homelab-memory" } }]);
  assert.equal(find(render(), "Combobox").props.value, "homelab-memory", "a created bank becomes the unsaved choice");
  assert.equal(contributor.isDirty, true);
  assert.ok(find(render(), "ConnectionTest"), "settings keep Test connection for setup diagnostics");
});

test("shows an administrator notice when the action is forbidden", async () => {
  const { plugin } = load();
  const rt = runtime();
  let registration;
  plugin.initialize(
    { registerTranslations() {}, registerIntegrationSettings: (r) => (registration = r), registerComponent() {} },
    {
      React: rt.React,
      jsx: rt.jsx,
      ui: { Alert: "Alert", Button: "Button", WorkspaceScopedSection: "WorkspaceScopedSection" },
      i18n: { t: (k) => k, useTranslation: () => ({ t: (k) => k }) },
      useSettingsSaveContributor() {},
      setIntegrationEnabled() {},
      api: { invokeAction: () => Promise.reject(Object.assign(new Error("forbidden"), { status: 403 })) },
    },
  );
  const element = registration.Component({ workspaceId: "ws-1" }).props.children("ws-1");
  rt.render(element.type, element.props);
  await tick();
  const tree = rt.render(element.type, element.props);
  const alert = find(tree, "Alert");
  assert.deepEqual(plain(alert.children), ["adminOnly"]);
  assert.equal(find(tree, "Button"), null, "no retry for a permission error");
});

function topBarHost(rt, respond) {
  const calls = [];
  const modals = [];
  const visits = [];
  const host = {
    React: rt.React,
    jsx: rt.jsx,
    ui: { Alert: "Alert", Button: "Button" },
    i18n: { t: (k) => k, useTranslation: () => ({ t: (k) => k }) },
    useSettingsSaveContributor() {},
    setIntegrationEnabled() {},
    navigate: (href) => visits.push(href),
    openModal(options) {
      const handle = { closed: false, close: () => (handle.closed = true) };
      modals.push({ options, handle });
      return handle;
    },
    api: {
      invokeAction(key, input) {
        calls.push([key, input]);
        return Promise.resolve(respond(key, input));
      },
    },
  };
  const components = {};
  const loaded = load();
  loaded.plugin.initialize(
    { registerTranslations() {}, registerIntegrationSettings() {}, registerComponent: (slot, c) => (components[slot] = c) },
    host,
  );
  return { host, calls, modals, visits, components, timers: loaded.timers };
}

// Renders a modal's content element down to the plugin component it wraps.
function renderModal(rt, modal) {
  const wrapper = modal.options.content();
  const inner = rt.render(wrapper.type, wrapper.props);
  return () => rt.render(inner.type, inner.props);
}

test("workspace chip hides when unbound and opens a filtered status popup", async () => {
  let bound = false;
  const rt = runtime();
  const status = {
    bound: true, bank: "homelab-memory", enabled: true, last_scan: "2026-12-07T12:00:00Z",
    counts: { exported: 142, processing: 3, retrying: 1, attention: 1 },
    problems: [{ id: "t1", title: "Fix Traefik dashboard routing", error: "cancelled operation" }], hidden: 2,
  };
  const { calls, modals, visits, components } = topBarHost(rt, (key) => (bound ? status : { bound: false }));
  const Chip = components["main-top-bar"];
  rt.render(Chip, { slotProps: { workspaceId: "ws-1" } });
  await tick();
  assert.equal(rt.render(Chip, { slotProps: { workspaceId: "ws-1" } }), null, "no chip without a bank");
  assert.equal(rt.render(Chip, { slotProps: { workspaceId: null } }), null, "no chip on the global home");

  bound = true;
  rt.render(Chip, { slotProps: { workspaceId: "ws-2" } });
  await tick();
  const chip = rt.render(Chip, { slotProps: { workspaceId: "ws-2" } });
  assert.equal(chip.props["aria-label"], "chipWorkspace");
  chip.props.onClick();
  assert.equal(modals.length, 1);

  const popup = renderModal(rt, modals[0]);
  popup();
  await tick();
  const tree = popup();
  const items = [];
  (function walk(node) {
    if (Array.isArray(node)) return node.forEach(walk);
    if (!node || typeof node !== "object") return;
    if (node.type === "li") items.push(node);
    (node.children || []).forEach(walk);
  })(tree);
  assert.equal(items.length, 2, "one readable problem plus the hidden-count line");
  assert.equal(items[1].children[0], "hiddenTasks");
  find(items[0], "Button").props.onClick();
  assert.deepEqual(visits, ["/t/t1"]);
  assert.equal(modals[0].handle.closed, true);
  assert.ok(find(tree, "ConnectionTest"), "connection test lives in the popup now");
  assert.ok(calls.every(([key]) => key === "status.workspace"));
});

test("task chip loads related memories only when its popup opens", async () => {
  const rt = runtime();
  const { calls, modals, components } = topBarHost(rt, (key, input) =>
    input.body && input.body.related
      ? { bound: true, bank: "homelab-memory", enabled: true, task: { state: "not_exported" }, error: "", memories: [{ text: "Coordinator needs the USB extension cable.", metadata: { task_id: "old" } }], withheld: 1 }
      : { bound: true, bank: "homelab-memory", enabled: true, task: { state: "not_exported" }, error: "" },
  );
  const Chip = components["chat-top-bar"];
  const props = { slotProps: { taskId: "task-1", workspaceId: "ws-1" } };
  rt.render(Chip, props);
  await tick();
  const chip = rt.render(Chip, props);
  assert.equal(chip.props["aria-label"], "chipTask");
  assert.ok(calls.every(([, input]) => !input.body), "the chip itself never runs recall");

  chip.props.onClick();
  const popup = renderModal(rt, modals[0]);
  popup();
  await tick();
  const tree = popup();
  assert.deepEqual(plain(calls.at(-1)), ["status.task", { taskId: "task-1", workspaceId: "ws-1", body: { related: true } }]);
  assert.equal(find(tree, "li").children[0], "Coordinator needs the USB extension cable.");
});

test("popups show errors with retry and chips never show another workspace's status", async () => {
  const rt = runtime();
  let failing = true;
  const ready = { bound: true, bank: "a-bank", enabled: true, counts: { exported: 1, processing: 0, retrying: 0, attention: 0 }, problems: [], hidden: 0, more: 0 };
  const task = { bound: true, bank: "a-bank", enabled: true, task: { state: "exported" }, error: "" };
  const { modals, components } = topBarHost(rt, (key, input) => {
    if (key === "status.task") return input.body ? Object.assign({ memories: [], withheld: 0, recall_error: true }, task) : task;
    if (input.workspaceId === "ws-b") return new Promise(() => {});
    if (failing && modals.length) return Promise.reject(Object.assign(new Error("down"), { status: 502 }));
    return ready;
  });

  const Chip = components["main-top-bar"];
  rt.render(Chip, { slotProps: { workspaceId: "ws-a" } });
  await tick();
  const chip = rt.render(Chip, { slotProps: { workspaceId: "ws-a" } });
  assert.ok(chip, "bound workspace shows a chip");
  rt.render(Chip, { slotProps: { workspaceId: "ws-b" } });
  await tick();
  assert.equal(rt.render(Chip, { slotProps: { workspaceId: "ws-b" } }), null, "ws-a's status must not show while ws-b loads");

  chip.props.onClick();
  const popup = renderModal(rt, modals[0]);
  popup();
  await tick();
  let tree = popup();
  assert.deepEqual(plain(find(tree, "Alert").children), ["unavailable"], "a failed load is an error, not endless loading");
  failing = false;
  find(tree, "Button").props.onClick();
  popup();
  await tick();
  tree = popup();
  assert.equal(find(tree, "Alert"), null, "retry recovers");

  const TaskChip = components["chat-top-bar"];
  const props = { slotProps: { taskId: "task-1", workspaceId: "ws-a" } };
  rt.render(TaskChip, props);
  await tick();
  rt.render(TaskChip, props).props.onClick();
  const taskPopup = renderModal(rt, modals[1]);
  taskPopup();
  await tick();
  tree = taskPopup();
  assert.equal(find(tree, "b").children[0], "state_exported", "task state survives a recall outage");
  assert.equal(find(tree, "p").children[0], "relatedUnavailable");
});

test("polling is single-flight: a slow status call never overlaps the next one", async () => {
  const rt = runtime();
  let inFlight = 0;
  let peak = 0;
  let release;
  const status = { bound: true, bank: "a-bank", enabled: true, counts: { exported: 1, processing: 0, retrying: 0, attention: 0 }, problems: [], hidden: 0, more: 0 };
  const { calls, timers, components } = topBarHost(rt, () => {
    inFlight++;
    peak = Math.max(peak, inFlight);
    return new Promise((resolve) => {
      release = () => {
        inFlight--;
        resolve(status);
      };
    });
  });
  const Chip = components["main-top-bar"];
  rt.render(Chip, { slotProps: { workspaceId: "ws-a" } });
  await tick();
  assert.equal(calls.length, 1);
  assert.equal(timers.length, 0, "no poll is scheduled while the first call is still running");
  release();
  await tick();
  assert.equal(timers.length, 1, "the next poll is scheduled once the call settles");
  timers.shift()();
  await tick();
  assert.equal(calls.length, 2);
  assert.equal(peak, 1, "calls never overlap");
});

test("host Action gets the count as badge and health as tone, not a composite icon", async () => {
  const rt = runtime();
  const failing = { bound: true, bank: "a-bank", enabled: true, scan_error: "viewer PAT expired", counts: { exported: 1, processing: 0, retrying: 0, attention: 0 }, problems: [], hidden: 0, more: 0 };
  const { host, components } = topBarHost(rt, () => failing);
  host.ui.Action = "Action";
  const Chip = components["main-top-bar"];
  rt.render(Chip, { slotProps: { workspaceId: "ws-a" } });
  await tick();
  const chip = rt.render(Chip, { slotProps: { workspaceId: "ws-a" } });
  assert.equal(chip.type, "Action");
  assert.equal(chip.props.icon, "🧠");
  assert.equal(chip.props.tone, "danger", "a failed scan turns the chip red");
  assert.equal(chip.props.badge, "!");
});

test("workspace popup pages by offset and falls back when a later page empties", async () => {
  const rt = runtime();
  let resolved = false;
  const page = (offset) => ({
    bound: true, bank: "a-bank", enabled: true, counts: { exported: 0, processing: 0, retrying: 0, attention: resolved ? 60 : 61 },
    problems: offset && !resolved ? [{ id: "task", title: "Readable later", error: "boom" }] : [],
    hidden: offset ? (resolved ? 0 : 10) : 50, more: offset ? 0 : 11, next: offset ? 0 : 50,
  });
  const { calls, modals, components, timers } = topBarHost(rt, (key, input) => page(input.body && input.body.offset));
  const Chip = components["main-top-bar"];
  rt.render(Chip, { slotProps: { workspaceId: "ws-a" } });
  await tick();
  rt.render(Chip, { slotProps: { workspaceId: "ws-a" } }).props.onClick();
  const popup = renderModal(rt, modals[0]);
  popup();
  await tick();
  const buttons = [];
  (function walk(node) {
    if (Array.isArray(node)) return node.forEach(walk);
    if (!node || typeof node !== "object") return;
    if (node.type === "Button") buttons.push(node);
    (node.children || []).forEach(walk);
  })(popup());
  buttons.find((b) => b.children[0] === "nextPage").props.onClick();
  popup();
  await tick();
  assert.deepEqual(plain(calls.at(-1)), ["status.workspace", { workspaceId: "ws-a", body: { offset: 50 } }]);
  let tree = popup();
  assert.equal(find(tree, "span").children[0], "Readable later");

  // The last problem on page two resolves while the first page still has 60; the next poll sees an empty page.
  resolved = true;
  timers.splice(0).forEach((fn) => fn());
  await tick();
  tree = popup();
  assert.ok(!JSON.stringify(plain(tree)).includes("allGood"), "never claims all good while attention is non-zero");
  popup();
  await tick();
  assert.deepEqual(plain(calls.at(-1)), ["status.workspace", { workspaceId: "ws-a" }], "empty later page falls back to page one");
});
