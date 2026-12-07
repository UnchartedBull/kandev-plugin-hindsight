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
  vm.runInNewContext(fs.readFileSync(path.join(__dirname, "bundle.js"), "utf8"), { window, AbortController });
  return registered;
}

// One component instance: hooks keep state across renders, effects run once per dependency change.
function runtime() {
  const slots = [];
  let cursor = 0;
  let pending = [];
  const React = {
    useState(initial) {
      const i = cursor++;
      if (!(i in slots)) slots[i] = initial;
      return [slots[i], (next) => (slots[i] = typeof next === "function" ? next(slots[i]) : next)];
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
  if (!tree || typeof tree !== "object") return null;
  if (tree.type === type) return tree;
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
  for (const name of ["Alert", "Button", "Label", "Combobox", "IntegrationEnabledControl", "WorkspaceScopedSection"]) ui[name] = name;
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
});

test("shows an administrator notice when the action is forbidden", async () => {
  const { plugin } = load();
  const rt = runtime();
  let registration;
  plugin.initialize(
    { registerTranslations() {}, registerIntegrationSettings: (r) => (registration = r) },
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
