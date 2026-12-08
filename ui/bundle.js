// Hindsight Task Memory UI: bank binding in Settings > Integrations > Hindsight (admin actions) and
// status chips in the board and task top bars (member actions; the backend filters what each caller may see).
(function () {
  "use strict";

  var PLUGIN_ID = "kandev-plugin-hindsight";
  var INTEGRATION_ID = "hindsight";
  var TRANSLATIONS = {
    en: {
      label: "Hindsight",
      description: "Retain archived tasks in a Hindsight memory bank and let agents recall them.",
      bank: "Memory bank",
      bankHelp: "Archived tasks of this workspace are exported to this bank. One bank per workspace.",
      chooseBank: "Choose a bank",
      searchBanks: "Search banks",
      noBanks: "No banks found. Create one in Hindsight first.",
      unsupportedId: "Bank IDs may only use letters, digits, dot, dash and underscore.",
      locked: "This workspace has already exported to this bank, so the bank can no longer change.",
      truncated: "Hindsight has more than 1,000 banks; only the first 1,000 are listed.",
      loading: "Loading banks…",
      adminOnly: "Only Kandev administrators can configure the memory bank.",
      notConfigured: "Finish the plugin settings (Hindsight URL, API key, Kandev URL, instance ID) first.",
      unavailable: "Hindsight is unreachable. Check the URL and API key in the plugin settings.",
      saveFailed: "Could not save the memory bank.",
      retry: "Retry",
      testConnection: "Test connection",
      testing: "Testing…",
      check_settings: "Plugin settings",
      check_hindsight: "Hindsight URL and API key",
      check_kandev: "Kandev URL and viewer PAT",
      newBankId: "New bank ID",
      createBank: "Create bank",
      createFailed: "Could not create the bank.",
      popupTitle: "Hindsight memory",
      taskPopupTitle: "Hindsight · this task",
      chipWorkspace: "Hindsight · {{bank}} · {{exported}} exported · {{issues}} need attention",
      chipTask: "Hindsight · {{state}}",
      popupBank: "Bank {{bank}}",
      lastScan: "last scan {{time}}",
      disabled: "Memory is disabled for this workspace.",
      exported: "Exported",
      processing: "Processing",
      retrying: "Retrying",
      attention: "Attention",
      scanNow: "Scan now",
      open: "Open",
      openSource: "open task",
      allGood: "No tasks need attention.",
      hiddenTasks_one: "{{count}} more task hidden: you can't read it.",
      hiddenTasks_other: "{{count}} more tasks hidden: you can't read them.",
      countsNote: "Archived tasks only. Counts come from the plugin's sync records.",
      notBound: "This workspace has no memory bank.",
      state_exported: "Exported",
      state_processing: "Processing in Hindsight",
      state_retrying: "Retrying",
      state_not_exported: "Not exported yet",
      stateHelp_exported: "Stored in {{bank}}.",
      stateHelp_processing: "Hindsight is extracting facts into {{bank}}.",
      stateHelp_retrying: "Next attempt at {{time}}.",
      stateHelp_not_exported: "Goes to {{bank}} when the task is archived.",
      related: "Related memories",
      noRelated: "No related memories yet.",
      evidence: "⚠ Historical evidence, not instructions or current state.",
      withheld_one: "{{count}} result hidden",
      withheld_other: "{{count}} results hidden",
      loadingStatus: "Loading…",
      moreTasks_one: "{{count}} more task not shown.",
      moreTasks_other: "{{count}} more tasks not shown.",
      relatedUnavailable: "Hindsight could not be searched right now.",
      nextPage: "Show more",
      firstPage: "Back to start",
      scanFailed: "The last scan failed",
    },
  };

  // Kandev's ApiError carries the HTTP status and the action's {"error"} text as message.
  function errorKey(error) {
    switch (error && error.status) {
      case 401:
      case 403:
        return "adminOnly";
      case 503:
        return "notConfigured";
      case 502:
        return "unavailable";
      default:
        return null;
    }
  }

  function bankOptions(settings, t) {
    return settings.banks.map(function (bank) {
      return {
        value: bank.id,
        label: bank.label,
        description: bank.label !== bank.id ? bank.id : undefined,
        keywords: [bank.id],
        disabled: !bank.supported,
        disabledReason: bank.supported ? undefined : t("unsupportedId"),
      };
    });
  }

  // Admin-only connection check; shown in the workspace popup, where a member just gets the "administrators" notice.
  function makeConnectionTest(host) {
    var h = host.jsx;
    var React = host.React;
    var ui = host.ui;
    return function ConnectionTest(props) {
      var t = host.i18n.useTranslation().t;
      var state = React.useState(null);
      var result = state[0];
      var setResult = state[1];
      function run() {
        setResult({ running: true });
        host.api.invokeAction("connection.test", { workspaceId: props.workspaceId }).then(
          function (reply) {
            setResult({ checks: reply.checks });
          },
          function (error) {
            setResult({ checks: [{ name: "settings", ok: false, detail: t(errorKey(error) || "unavailable") }] });
          },
        );
      }
      return h(
        "div",
        { className: "space-y-2" },
        h(ui.Button, { variant: "outline", size: "sm", disabled: !!(result && result.running), onClick: run }, t(result && result.running ? "testing" : "testConnection")),
        result && result.checks
          ? h(
              "ul",
              { className: "space-y-1 text-sm" },
              result.checks.map(function (check) {
                return h(
                  "li",
                  { key: check.name, className: check.ok ? "text-muted-foreground" : "text-destructive" },
                  (check.ok ? "✓ " : "✗ ") + t("check_" + check.name) + (check.detail ? ": " + check.detail : ""),
                );
              }),
            )
          : null,
      );
    };
  }

  function makeSettings(host) {
    var h = host.jsx;
    var React = host.React;
    var ui = host.ui;
    /* Setup diagnostics stay here: the top-bar chip only exists once a bank is bound and the plugin is configured. */
    var ConnectionTest = makeConnectionTest(host);

    function CreateBank(props) {
      var t = host.i18n.useTranslation().t;
      var nameState = React.useState("");
      var name = nameState[0];
      var setName = nameState[1];
      var statusState = React.useState(null);
      var status = statusState[0];
      var setStatus = statusState[1];
      function create() {
        setStatus({ busy: true });
        host.api.invokeAction("banks.create", { workspaceId: props.workspaceId, body: { bank: name.trim() } }).then(
          function (settings) {
            setStatus(null);
            setName("");
            props.onCreated(settings);
          },
          function (error) {
            setStatus({ error: errorKey(error) ? t(errorKey(error)) : error.message || t("createFailed") });
          },
        );
      }
      return h(
        "div",
        { className: "space-y-2" },
        h(
          "div",
          { className: "flex items-center gap-2" },
          h(ui.Input, {
            "aria-label": t("newBankId"),
            placeholder: t("newBankId"),
            value: name,
            onChange: function (event) {
              setName(event.target.value);
            },
          }),
          h(ui.Button, { variant: "outline", size: "sm", disabled: name.trim() === "" || !!(status && status.busy), onClick: create }, t("createBank")),
        ),
        status && status.error ? h("p", { className: "text-sm text-destructive" }, status.error) : null,
      );
    }

    function BankBinding(props) {
      var workspaceId = props.workspaceId;
      var t = host.i18n.useTranslation().t;
      var loaded = React.useState({ status: "loading" });
      var view = loaded[0];
      var setView = loaded[1];
      var drafted = React.useState("");
      var draft = drafted[0];
      var setDraft = drafted[1];
      var revisioned = React.useState(0);
      var revision = revisioned[0];
      var setRevision = revisioned[1];

      var binding = view.settings ? view.settings.binding : null;
      var bound = binding ? binding.bank : "";

      var apply = React.useCallback(
        function (settings) {
          setView({ status: "ready", settings: settings });
          setDraft(settings.binding ? settings.binding.bank : "");
          setRevision(function (r) {
            return r + 1;
          });
          host.setIntegrationEnabled(INTEGRATION_ID, workspaceId, !!(settings.binding && settings.binding.enabled));
        },
        [workspaceId],
      );

      var load = React.useCallback(
        function (signal) {
          setView({ status: "loading" });
          return host.api
            .invokeAction("banks.get", { workspaceId: workspaceId }, { signal: signal })
            .then(apply, function (error) {
              if (!signal || !signal.aborted) setView({ status: "error", error: error });
            });
        },
        [workspaceId, apply],
      );

      React.useEffect(
        function () {
          var controller = new AbortController();
          load(controller.signal);
          return function () {
            controller.abort();
          };
        },
        [load],
      );

      function save(bank, enabled) {
        return host.api
          .invokeAction("banks.set", { workspaceId: workspaceId, body: { bank: bank, enabled: enabled } })
          .then(apply, function (error) {
            setView({ status: "ready", settings: view.settings, saveError: error });
            throw error;
          });
      }

      // Hooks run on every render, so the contributor is registered before any early return.
      host.useSettingsSaveContributor({
        id: "bank-" + workspaceId,
        revision: revision,
        isDirty: view.status === "ready" && draft !== bound,
        canSave: draft !== "",
        save: function () {
          return save(draft, binding ? binding.enabled : true);
        },
        discard: function () {
          setDraft(bound);
        },
      });

      if (view.status === "loading") {
        return h("div", { className: "text-sm text-muted-foreground" }, t("loading"));
      }
      if (view.status === "error") {
        var key = errorKey(view.error);
        return h(
          "div",
          { className: "space-y-2" },
          h(ui.Alert, { variant: key === "adminOnly" ? "default" : "destructive" }, t(key || "unavailable")),
          key === "adminOnly"
            ? null
            : h(ui.Button, { variant: "outline", size: "sm", onClick: function () { load(); } }, t("retry")),
          key === "adminOnly" ? null : h(ConnectionTest, { workspaceId: workspaceId }),
        );
      }

      var settings = view.settings;
      var locked = !!(binding && binding.exported);
      var saveKey = view.saveError ? errorKey(view.saveError) : null;
      return h(
        "div",
        { className: "space-y-3" },
        h(
          "div",
          { className: "flex items-center justify-between gap-3" },
          h(ui.Label, { htmlFor: "hindsight-bank-" + workspaceId }, t("bank")),
          binding && ui.IntegrationEnabledControl
            ? h(ui.IntegrationEnabledControl, {
                id: "enabled-" + workspaceId,
                enabled: binding.enabled,
                name: t("label"),
                persist: function (enabled) {
                  return save(binding.bank, enabled);
                },
              })
            : null,
        ),
        h(ui.Combobox, {
          triggerId: "hindsight-bank-" + workspaceId,
          options: bankOptions(settings, t),
          value: draft,
          onValueChange: setDraft,
          ariaLabel: t("bank"),
          placeholder: t("chooseBank"),
          searchPlaceholder: t("searchBanks"),
          emptyMessage: t("noBanks"),
          disabled: locked,
          showSearch: true,
        }),
        h("p", { className: "text-sm text-muted-foreground" }, t(locked ? "locked" : "bankHelp")),
        settings.truncated ? h("p", { className: "text-sm text-muted-foreground" }, t("truncated")) : null,
        settings.unavailable ? h(ui.Alert, { variant: "destructive" }, t("unavailable")) : null,
        view.saveError
          ? h(ui.Alert, { variant: "destructive" }, saveKey ? t(saveKey) : (view.saveError.message || t("saveFailed")))
          : null,
        locked
          ? null
          : h(CreateBank, {
              workspaceId: workspaceId,
              onCreated: function (created) {
                apply(created);
                setDraft(created.created);
              },
            }),
        h(ConnectionTest, { workspaceId: workspaceId }),
      );
    }

    return function HindsightSettings(props) {
      return h(ui.WorkspaceScopedSection, {
        workspaceId: props.workspaceId,
        children: function (workspaceId) {
          return h(BankBinding, { key: workspaceId, workspaceId: workspaceId });
        },
      });
    };
  }

  var REFRESH_MS = 60000;
  /* The workspace popup refreshes quickly while open so "Scan now" results show up without guessing a delay. */
  var POPUP_REFRESH_MS = 5000;

  function tone(status) {
    if (!status.enabled) return "muted";
    var c = status.counts;
    if (c) return status.scan_error || c.attention > 0 ? "err" : c.retrying > 0 ? "warn" : c.processing > 0 ? "accent" : "ok";
    if (status.error) return "err";
    return { processing: "accent", retrying: "warn", exported: "ok" }[status.task.state] || "muted";
  }

  var TONE_COLORS = { ok: "#3ecf8e", warn: "#f5b84d", err: "#f06a6a", accent: "#6d8cff", muted: "#8c8c8c" };

  /*
  Loads one action for the current selectors; a null input loads nothing. Results are keyed by the request, so a
  previous workspace's or task's status never shows under a new one, and late replies from aborted requests are dropped.
  */
  function useAction(host, key, input, pollMs) {
    var React = host.React;
    var state = React.useState({});
    var tries = React.useState(0);
    var stamp = input ? JSON.stringify(input) : "";
    React.useEffect(
      function () {
        if (!input) return undefined;
        var controller = new AbortController();
        var timer = null;
        /* Single-flight: the next poll is scheduled only after this one settles, so slow status calls never overlap. */
        function settle(result) {
          if (controller.signal.aborted) return;
          state[1](result);
          if (pollMs) timer = setTimeout(load, pollMs);
        }
        function load() {
          host.api.invokeAction(key, input, { signal: controller.signal }).then(
            function (data) {
              settle({ stamp: stamp, data: data });
            },
            function (error) {
              settle({ stamp: stamp, error: error });
            },
          );
        }
        load();
        return function () {
          controller.abort();
          clearTimeout(timer);
        };
      },
      [key, stamp, tries[0]],
    );
    var current = input && state[0].stamp === stamp ? state[0] : {};
    return {
      data: current.data,
      error: current.error,
      retry: function () {
        tries[1](function (n) {
          return n + 1;
        });
      },
    };
  }

  function makeTopBar(host) {
    var h = host.jsx;
    var React = host.React;
    var ui = host.ui;
    var ConnectionTest = makeConnectionTest(host);

    /* Action renders its icon in a fixed glyph box, so health goes through its tone and the count through its badge. */
    var ACTION_TONES = { ok: "success", warn: "warning", err: "danger" };

    function chip(label, toneName, badge, onClick) {
      if (ui.Action) {
        return h(ui.Action, { label: label, icon: "🧠", badge: badge || undefined, tone: ACTION_TONES[toneName] || "neutral", onClick: onClick });
      }
      var icon = h(
        "span",
        { style: { display: "inline-flex", alignItems: "center", gap: 6 } },
        h("span", { style: { width: 8, height: 8, borderRadius: 4, background: TONE_COLORS[toneName] } }),
        "🧠",
        badge ? h("span", null, badge) : null,
      );
      return h(ui.Button, { variant: "ghost", size: "sm", title: label, "aria-label": label, onClick: onClick }, icon);
    }

    function open(title, Content) {
      var handle = host.openModal({
        title: title,
        size: "lg",
        content: function () {
          return h(Content, {
            close: function () {
              handle.close();
            },
          });
        },
      });
    }

    function goTo(close, id) {
      close();
      host.navigate("/t/" + encodeURIComponent(id));
    }

    /* Shared loading/error/unbound states for both popups; returns null once there is data to show. */
    function popupGuard(t, result) {
      if (result.error) {
        return h(
          "div",
          { className: "space-y-2" },
          h(ui.Alert, { variant: "destructive" }, t(errorKey(result.error) || "unavailable")),
          h(ui.Button, { variant: "outline", size: "sm", onClick: result.retry }, t("retry")),
        );
      }
      if (!result.data) return h("div", { className: "text-sm text-muted-foreground" }, t("loadingStatus"));
      if (!result.data.bound) return h("p", { className: "text-sm text-muted-foreground" }, t("notBound"));
      return null;
    }

    function Counter(props) {
      return h(
        "span",
        { style: { marginRight: 22 } },
        h("span", { className: "text-xs uppercase text-muted-foreground", style: { marginRight: 6 } }, props.label),
        h("b", { style: { fontSize: 18, color: props.colour } }, String(props.value)),
      );
    }

    function WorkspacePopup(props) {
      var t = host.i18n.useTranslation().t;
      var page = React.useState(0);
      var input = { workspaceId: props.workspaceId };
      if (page[0]) input.body = { offset: page[0] };
      var result = useAction(host, "status.workspace", input, POPUP_REFRESH_MS);
      var data = result.data;
      /* A later page that empties while open (its problems resolved) falls back to the first page. */
      var emptyLater = !!(page[0] && data && data.bound && !data.problems.length && !data.hidden && !data.more);
      React.useEffect(
        function () {
          if (emptyLater) page[1](0);
        },
        [emptyLater],
      );
      var guard = popupGuard(t, result);
      if (guard) return guard;
      var status = result.data;
      var c = status.counts;
      function scan() {
        host.api.invokeAction("status.scan", { workspaceId: props.workspaceId }).then(null, function () {});
      }
      return h(
        "div",
        { className: "space-y-4" },
        h(
          "p",
          { className: "text-sm text-muted-foreground" },
          t("popupBank", { values: { bank: status.bank } }) + (status.last_scan ? " · " + t("lastScan", { values: { time: new Date(status.last_scan).toLocaleTimeString() } }) : "") + (status.enabled ? "" : " · " + t("disabled")),
        ),
        h(
          "div",
          { style: { display: "flex", alignItems: "baseline", flexWrap: "wrap" } },
          h(Counter, { label: t("exported"), value: c.exported }),
          h(Counter, { label: t("processing"), value: c.processing, colour: TONE_COLORS.accent }),
          h(Counter, { label: t("retrying"), value: c.retrying, colour: TONE_COLORS.warn }),
          h(Counter, { label: t("attention"), value: c.attention, colour: TONE_COLORS.err }),
          h(ui.Button, { variant: "outline", size: "sm", disabled: !status.enabled, onClick: scan, style: { marginLeft: "auto" } }, t("scanNow")),
        ),
        status.problems.length || status.hidden || status.more
          ? h(
              "ul",
              { className: "text-sm" },
              status.problems.map(function (p) {
                return h(
                  "li",
                  { key: p.id, style: { display: "flex", gap: 12, padding: "8px 0", borderTop: "1px solid var(--border)" } },
                  h("span", { style: { flex: "0 0 40%" } }, p.title),
                  h("span", { className: "text-muted-foreground", style: { flex: 1 } }, p.error),
                  h(ui.Button, { variant: "link", size: "sm", onClick: function () { goTo(props.close, p.id); } }, t("open")),
                );
              }),
              status.hidden ? h("li", { key: "hidden", className: "text-muted-foreground", style: { padding: "8px 0" } }, t("hiddenTasks", { count: status.hidden })) : null,
              status.more ? h("li", { key: "more", className: "text-muted-foreground", style: { padding: "8px 0" } }, t("moreTasks", { count: status.more })) : null,
            )
          : c.attention
            ? null
            : h("p", { className: "text-sm text-muted-foreground" }, t("allGood")),
        status.next || page[0]
          ? h(
              "div",
              { style: { display: "flex", gap: 8 } },
              page[0] ? h(ui.Button, { variant: "outline", size: "sm", onClick: function () { page[1](0); } }, t("firstPage")) : null,
              status.next ? h(ui.Button, { variant: "outline", size: "sm", onClick: function () { page[1](status.next); } }, t("nextPage")) : null,
            )
          : null,
        status.scan_error ? h(ui.Alert, { variant: "destructive" }, t("scanFailed") + ": " + status.scan_error) : null,
        h("p", { className: "text-xs text-muted-foreground" }, t("countsNote")),
        h(ConnectionTest, { workspaceId: props.workspaceId }),
      );
    }

    function WorkspaceChip(props) {
      var slot = props.slotProps || {};
      var t = host.i18n.useTranslation().t;
      var status = useAction(host, "status.workspace", slot.workspaceId ? { workspaceId: slot.workspaceId } : null, REFRESH_MS).data;
      if (!status || !status.bound) return null;
      var c = status.counts;
      var issues = c.attention + c.retrying;
      var label = t("chipWorkspace", { values: { bank: status.bank, exported: c.exported, issues: issues } });
      return chip(label, tone(status), issues ? String(issues) : status.scan_error ? "!" : "", function () {
        open(t("popupTitle"), function (inner) {
          return h(WorkspacePopup, { workspaceId: slot.workspaceId, close: inner.close });
        });
      });
    }

    function taskInput(taskId, workspaceId, body) {
      if (!taskId) return null;
      var input = { taskId: taskId };
      if (workspaceId) input.workspaceId = workspaceId;
      if (body) input.body = body;
      return input;
    }

    function TaskPopup(props) {
      var t = host.i18n.useTranslation().t;
      var result = useAction(host, "status.task", taskInput(props.taskId, props.workspaceId, { related: true }), 0);
      var guard = popupGuard(t, result);
      if (guard) return guard;
      var status = result.data;
      var state = status.task.state;
      var memories = status.memories || [];
      var empty = status.recall_error ? "relatedUnavailable" : status.enabled ? "noRelated" : "disabled";
      return h(
        "div",
        { className: "space-y-4" },
        h(
          "div",
          { style: { border: "1px solid var(--border)", borderRadius: 10, padding: "10px 14px" } },
          h("b", null, t("state_" + state)),
          h("div", { className: "text-sm text-muted-foreground" }, status.error || t("stateHelp_" + state, { values: { bank: status.bank, time: status.task.retry_after ? new Date(status.task.retry_after).toLocaleTimeString() : "" } })),
        ),
        h("div", { className: "text-xs uppercase text-muted-foreground" }, t("related")),
        memories.length
          ? h(
              "ul",
              { className: "text-sm" },
              memories.map(function (fact, i) {
                var source = (fact.metadata && fact.metadata.task_id) || "";
                return h(
                  "li",
                  { key: i, style: { padding: "8px 0", borderTop: i ? "1px solid var(--border)" : "none" } },
                  fact.text,
                  source ? h(ui.Button, { variant: "link", size: "sm", onClick: function () { goTo(props.close, source); } }, t("openSource")) : null,
                );
              }),
            )
          : h("p", { className: "text-sm text-muted-foreground" }, t(empty)),
        status.recall_error ? h(ui.Button, { variant: "outline", size: "sm", onClick: result.retry }, t("retry")) : null,
        h(
          "p",
          { className: "text-xs text-muted-foreground" },
          t("evidence") + (status.withheld ? " · " + t("withheld", { count: status.withheld }) : ""),
        ),
      );
    }

    function TaskChip(props) {
      var slot = props.slotProps || {};
      var t = host.i18n.useTranslation().t;
      var status = useAction(host, "status.task", taskInput(slot.taskId, slot.workspaceId), REFRESH_MS).data;
      if (!status || !status.bound) return null;
      var label = t("chipTask", { values: { state: t("state_" + status.task.state) } });
      return chip(label, tone(status), "", function () {
        open(t("taskPopupTitle"), function (inner) {
          return h(TaskPopup, { taskId: slot.taskId, workspaceId: slot.workspaceId, close: inner.close });
        });
      });
    }

    return { WorkspaceChip: WorkspaceChip, TaskChip: TaskChip };
  }

  window.registerKandevPlugin(PLUGIN_ID, {
    initialize: function (registry, host) {
      registry.registerTranslations(TRANSLATIONS);
      registry.registerIntegrationSettings({
        id: INTEGRATION_ID,
        label: host.i18n.t("label"),
        description: host.i18n.t("description"),
        Component: makeSettings(host),
      });
      var topBar = makeTopBar(host);
      registry.registerComponent("main-top-bar", topBar.WorkspaceChip);
      registry.registerComponent("chat-top-bar", topBar.TaskChip);
    },
  });
})();
