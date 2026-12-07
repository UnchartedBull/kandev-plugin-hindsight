// Hindsight Task Memory: Settings > Integrations > Hindsight. Kandev owns workspace selection;
// this page binds the routed workspace to an existing Hindsight bank through admin-only actions.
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

  function makeSettings(host) {
    var h = host.jsx;
    var React = host.React;
    var ui = host.ui;

    function ConnectionTest(props) {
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
    }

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

  window.registerKandevPlugin(PLUGIN_ID, {
    initialize: function (registry, host) {
      registry.registerTranslations(TRANSLATIONS);
      registry.registerIntegrationSettings({
        id: INTEGRATION_ID,
        label: host.i18n.t("label"),
        description: host.i18n.t("description"),
        Component: makeSettings(host),
      });
    },
  });
})();
