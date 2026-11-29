import { useEffect, useState } from "react";
import { api } from "../api";
import { t, LOCALES, setLocale, getLocale, type Locale } from "../i18n";

const FLAGS: [string, string][] = [
  ["enableWorkIQ", "Work IQ"],
  ["enableMemoryV2", "Memory V2"],
  // Commented out: these optionsSets flags are either unused/unrecognized by M365 Copilot upstream
  // or already hardcoded in WebSocket URL variants (enableCodeCanvas).
  // ["enableDeepWork", "Deep Work"],
  // ["enableComputerUse", "Computer Use"],
  // ["enableRealtimeVoice", "Realtime Voice"],
  // ["enableSystemPromptOverride", "System Prompt Override"],
  // ["enableDesignerImageGen4o", "Designer Image 4o"],
  // ["enableCodeCanvas", "Code Canvas"],
  // ["enableSydneyReconnect", "Sydney Reconnect"],
];

const NUM_FIELDS: { key: string; id: string; label: string }[] = [
  { key: "chatTimeoutSeconds", id: "fChatTimeout", label: "Chat timeout (5-3600s)" },
  { key: "firstTokenTimeoutSeconds", id: "fFirstTokenTimeout", label: "First token timeout (15-600s)" },
  { key: "imageTimeoutSeconds", id: "fImageTimeout", label: "Image timeout (5-3600s)" },
  { key: "contextWindow", id: "fContextWindow", label: "Context window" },
  { key: "maxOutputTokens", id: "fMaxOutput", label: "Max output tokens" },
  { key: "maxToolCallsPerTurn", id: "fMaxToolCalls", label: "Max tool calls/turn (1-64)" },
  { key: "maxToolRounds", id: "fMaxToolRounds", label: "Max tool rounds (1-512)" },
  { key: "maxConversationMessages", id: "fMaxConv", label: "Max conversation messages" },
  { key: "accountConcurrencyLimit", id: "fAcctConc", label: "Account concurrency (1-64)" },
  { key: "rateLimitCooldownSeconds", id: "fCooldown", label: "Rate limit cooldown (5-3600s)" },
  { key: "transientThrottledCooldownSeconds", id: "fTransient", label: "Transient throttle cooldown (5-600s)" },
];

type Mapping = { publicModel: string; upstreamTone: string; displayName?: string; defaultReasoningLevel?: string };

export function SettingsPage({ push }: { push: (m: string, k?: "success" | "error" | "info") => void }) {
  const [v, setV] = useState<Record<string, any>>({});
  const [mappings, setMappings] = useState<Mapping[]>([]);
  const [tones, setTones] = useState<string[]>([]);
  const [syncingTones, setSyncingTones] = useState(false);
  const [autoStart, setAutoStart] = useState(false);
  const [autoStartSupported, setAutoStartSupported] = useState(true);
  const [newModel, setNewModel] = useState<Mapping>({ publicModel: "", upstreamTone: "", displayName: "", defaultReasoningLevel: "medium" });
  const [locale, setLocaleState] = useState<Locale>(getLocale());

  const load = async () => {
    try {
      const d = await api("/api/admin/settings");
      const s = d.settings ?? {};
      setV(s);
      setMappings(s.modelMappings ?? []);
      setTones(d.upstreamTones ?? []);
      setAutoStartSupported(d.autoStartSupported !== false);
      setAutoStart(!!d.autoStart);
    } catch (e: any) {
      push(String(e?.message ?? e), "error");
    }
  };

  useEffect(() => {
    load();
  }, []);

  const syncTones = async () => {
    setSyncingTones(true);
    try {
      const result = await api("/api/admin/models/sync", { method: "POST" });
      setTones(result.upstream_tones ?? []);
      const summary = [`${t("Upstream tones synced")} (${result.published_models ?? 0})`];
      if (result.skipped_conflicts) summary.push(`${t("ID conflicts skipped")} (${result.skipped_conflicts})`);
      if (result.failed_accounts) summary.push(`${t("Accounts pending sync")} (${result.failed_accounts})`);
      push(summary.join(" · "), summary.length > 1 ? "info" : "success");
    } catch (e: any) {
      push(String(e?.message ?? e), "error");
    } finally {
      setSyncingTones(false);
    }
  };

  const num = (id: string): number | undefined => {
    const el = document.getElementById(id) as HTMLInputElement | null;
    const raw = el?.value.trim();
    if (!raw) return undefined;
    const n = parseInt(raw, 10);
    return Number.isNaN(n) ? undefined : n;
  };

  const save = async () => {
    try {
      const body: Record<string, unknown> = { modelMappings: mappings };
      for (const f of NUM_FIELDS) {
        const n = num(f.id);
        if (n !== undefined) body[f.key] = n;
      }
      body.scenario = v.scenario ?? "OfficeWebIncludedCopilot";
      body.licenseType = v.licenseType ?? "Starter";
      body.logLevel = v.logLevel ?? "info";
      body.listenAddress = (document.getElementById("fListen") as HTMLInputElement)?.value.trim() || undefined;
      document.querySelectorAll<HTMLInputElement>("input[data-ff]").forEach((c) => {
        body[c.dataset.ff!] = c.checked;
      });
      if (autoStartSupported) body.autoStart = autoStart;
      const resp = await api("/api/admin/settings", { method: "PUT", body: JSON.stringify(body) });
      push(t("Settings saved"), "success");
      if (resp?.autoStartError) push(String(resp.autoStartError), "error");
      else if (resp?.autoStartApplied === true) push(t("Auto start enabled"), "success");
      else if (resp?.autoStartApplied === false && resp?.autoStart === false) push(t("Auto start disabled"), "info");
    } catch (e: any) {
      push(String(e?.message ?? e), "error");
    }
  };

  const addMapping = () => {
    const id = newModel.publicModel.trim();
    if (!id) {
      push(t("Enter public model id"), "error");
      return;
    }
    if (!/^[A-Za-z0-9._-]{1,128}$/.test(id)) {
      push(t("Invalid model id"), "error");
      return;
    }
    if (!tones.includes(newModel.upstreamTone)) {
      push(t("Select an upstream tone"), "error");
      return;
    }
    if (mappings.some((m) => m.publicModel.toLowerCase() === id.toLowerCase())) {
      push(t("Mapping already exists"), "error");
      return;
    }
    setMappings([...mappings, { ...newModel, publicModel: id, displayName: newModel.displayName?.trim() || id }]);
    setNewModel({ publicModel: "", upstreamTone: newModel.upstreamTone, displayName: "", defaultReasoningLevel: "medium" });
  };

  const gr = (k: string) => v[k] ?? "";
  const gc = (k: string) => !!v[k];

  return (
    <div>
      {/* Requests & models */}
      <div className="card">
        <div className="card-head"><span>{t("Requests & models")}</span></div>
        <div className="card-body" style={{ display: "grid", gridTemplateColumns: "repeat(auto-fit, minmax(210px, 1fr))", gap: 14 }}>
          {NUM_FIELDS.slice(0, 8).map((f) => (
            <div className="form-group" style={{ margin: 0 }} key={f.id}>
              <label className="form-label" htmlFor={f.id}>{t(f.label)}</label>
              <input className="form-input" id={f.id} type="number" defaultValue={gr(f.key) as number} key={`${f.id}-${gr(f.key)}`} />
            </div>
          ))}
        </div>
      </div>

      {/* Accounts & limits */}
      <div className="card">
        <div className="card-head"><span>{t("Accounts & limits")}</span></div>
        <div className="card-body" style={{ display: "grid", gridTemplateColumns: "repeat(auto-fit, minmax(210px, 1fr))", gap: 14 }}>
          {NUM_FIELDS.slice(8).map((f) => (
            <div className="form-group" style={{ margin: 0 }} key={f.id}>
              <label className="form-label" htmlFor={f.id}>{t(f.label)}</label>
              <input className="form-input" id={f.id} type="number" defaultValue={gr(f.key) as number} key={`${f.id}-${gr(f.key)}`} />
            </div>
          ))}
          <div className="form-group" style={{ margin: 0 }}>
            <label className="form-label" htmlFor="fScenario">{t("Scenario")}</label>
            <select className="form-input" id="fScenario" value={gr("scenario") || "OfficeWebIncludedCopilot"} onChange={(e) => setV({ ...v, scenario: e.target.value })}>
              {["OfficeWebIncludedCopilot", "OfficeWebPaidCopilot", "officeweb", "Bizchat", "CopilotConsumer", "Chathub"].map((s) => (
                <option key={s} value={s}>{s}</option>
              ))}
            </select>
          </div>
          <div className="form-group" style={{ margin: 0 }}>
            <label className="form-label" htmlFor="fLicense">{t("License")}</label>
            <select className="form-input" id="fLicense" value={gr("licenseType") || "Starter"} onChange={(e) => setV({ ...v, licenseType: e.target.value })}>
              {["Starter", "Premium", "Free", "BCAIS", "BCSWW", "BCWAF", "BCWBF"].map((s) => (
                <option key={s} value={s}>{s}</option>
              ))}
            </select>
          </div>
          <div className="form-group" style={{ margin: 0 }}>
            <label className="form-label" htmlFor="fLogLevel">{t("Log level")}</label>
            <select className="form-input" id="fLogLevel" value={gr("logLevel") || "info"} onChange={(e) => setV({ ...v, logLevel: e.target.value })}>
              {["silent", "error", "warn", "info", "debug"].map((s) => (
                <option key={s} value={s}>{s}</option>
              ))}
            </select>
          </div>
        </div>
      </div>

      {/* Feature flags */}
      <div className="card">
        <div className="card-head"><span>{t("Feature flags")}</span></div>
        <div className="card-body" style={{ display: "grid", gridTemplateColumns: "repeat(auto-fit, minmax(210px, 1fr))", gap: 8 }}>
          {FLAGS.map(([key, label]) => (
            <label key={key} style={{ display: "flex", alignItems: "center", gap: 8, fontSize: 12.5 }}>
              <input type="checkbox" data-ff={key} defaultChecked={gc(key)} key={`ff-${key}-${gc(key)}`} />
              {t(label)}
            </label>
          ))}
        </div>
      </div>

      {/* Model mappings */}
      <div className="card">
        <div className="card-head" style={{ display: "flex", justifyContent: "space-between", alignItems: "center" }}>
          <span>{t("Model mappings")}</span>
          <button type="button" className="btn btn-sm" disabled={syncingTones || tones.length === 0} onClick={syncTones}>
            {t(syncingTones ? "Syncing tones…" : "Sync tones")}
          </button>
        </div>
        <div className="card-body form-hint">{t("Sync fetches the model selector visible to each enabled signed-in Copilot account and publishes available model IDs automatically.")}</div>
        <div className="table-wrap">
          <table className="table">
            <thead>
              <tr><th>{t("Public model")}</th><th>{t("Upstream tone")}</th><th>{t("Display name")}</th><th>{t("Reasoning")}</th><th></th></tr>
            </thead>
            <tbody>
              {mappings.length === 0 ? (
                <tr><td colSpan={5} className="empty">—</td></tr>
              ) : (
                mappings.map((m, i) => (
                  <tr key={`${m.publicModel}-${i}`}>
                    <td><b>{m.publicModel}</b></td>
                    <td style={{ fontSize: 12 }}>{m.upstreamTone}</td>
                    <td style={{ fontSize: 12 }}>{m.displayName}</td>
                    <td style={{ fontSize: 12 }}>{m.defaultReasoningLevel}</td>
                    <td style={{ textAlign: "right" }}>
                      <button className="btn btn-sm danger" onClick={() => setMappings(mappings.filter((_, j) => j !== i))}>{t("Delete")}</button>
                    </td>
                  </tr>
                ))
              )}
            </tbody>
          </table>
        </div>
        <div className="card-body" style={{ display: "flex", gap: 8, flexWrap: "wrap", alignItems: "flex-end" }}>
          <div className="form-group" style={{ margin: 0, width: 160 }}>
            <label className="form-label">{t("Public model")}</label>
            <input className="form-input" style={{ minHeight: 32, padding: "5px 9px", fontSize: 12 }} value={newModel.publicModel} onChange={(e) => setNewModel({ ...newModel, publicModel: e.target.value })} placeholder="gpt-5.7-chat" />
          </div>
          <div className="form-group" style={{ margin: 0, width: 190 }}>
            <label className="form-label" htmlFor="fUpstreamTone">{t("Upstream tone")}</label>
            <select id="fUpstreamTone" className="form-input" style={{ minHeight: 32, padding: "5px 9px", fontSize: 12 }} value={tones.includes(newModel.upstreamTone) ? newModel.upstreamTone : ""} onChange={(e) => setNewModel({ ...newModel, upstreamTone: e.target.value })}>
              <option value="" disabled>{t("Select an upstream tone")}</option>
              {tones.map((s) => (<option key={s} value={s}>{s}</option>))}
            </select>
          </div>
          <div className="form-group" style={{ margin: 0, width: 130 }}>
            <label className="form-label">{t("Display name")}</label>
            <input className="form-input" style={{ minHeight: 32, padding: "5px 9px", fontSize: 12 }} value={newModel.displayName} onChange={(e) => setNewModel({ ...newModel, displayName: e.target.value })} />
          </div>
          <div className="form-group" style={{ margin: 0, width: 110 }}>
            <label className="form-label">{t("Reasoning")}</label>
            <select className="form-input" style={{ minHeight: 32, padding: "5px 9px", fontSize: 12 }} value={newModel.defaultReasoningLevel} onChange={(e) => setNewModel({ ...newModel, defaultReasoningLevel: e.target.value })}>
              {["none", "minimal", "low", "medium", "high", "xhigh"].map((s) => (<option key={s} value={s}>{s}</option>))}
            </select>
          </div>
          <button className="btn btn-sm primary" style={{ marginBottom: 14 }} onClick={addMapping}>{t("Add")}</button>
        </div>
      </div>

      {/* System */}
      <div className="card">
        <div className="card-head"><span>{t("System")}</span></div>
        <div className="card-body" style={{ display: "grid", gridTemplateColumns: "repeat(auto-fit, minmax(210px, 1fr))", gap: 14, alignItems: "end" }}>
          <div className="form-group" style={{ margin: 0 }}>
            <label style={{ display: "flex", alignItems: "center", gap: 8, fontSize: 12.5 }}>
              <input type="checkbox" checked={autoStart} onChange={(e) => setAutoStart(e.target.checked)} disabled={!autoStartSupported} />
              {t("Auto start")}
            </label>
          </div>
          <div className="form-group" style={{ margin: 0 }}>
            <label className="form-label">{t("Log location")}</label>
            <input className="form-input" readOnly value={gr("debugLogPath") ? String(gr("debugLogPath")) : "stdout / stderr (M365_DEBUG_LOG)"} style={{ fontSize: 12 }} />
          </div>
        </div>
      </div>

      {/* General */}
      <div className="card">
        <div className="card-body" style={{ display: "grid", gridTemplateColumns: "repeat(auto-fit, minmax(210px, 1fr))", gap: 14 }}>
          <div className="form-group" style={{ margin: 0 }}>
            <label className="form-label" htmlFor="fListen">{t("Listen address (restart required)")}</label>
            <input className="form-input" id="fListen" defaultValue={gr("listenAddress") as string} placeholder="127.0.0.1:4141" key={`l-${gr("listenAddress")}`} />
          </div>
          <div className="form-group" style={{ margin: 0 }}>
            <label className="form-label" htmlFor="fLocale">{t("Language")}</label>
            <select
              className="form-input"
              id="fLocale"
              value={locale}
              onChange={(e) => {
                const l = e.target.value as Locale;
                setLocale(l);
                setLocaleState(l);
              }}
            >
              {LOCALES.map((l) => (<option key={l.id} value={l.id}>{l.label}</option>))}
            </select>
          </div>
        </div>
        <div className="card-body" style={{ display: "flex", gap: 8, borderTop: "1px solid var(--line)" }}>
          <button className="btn primary" onClick={save}>{t("Save settings")}</button>
          <button className="btn" onClick={load}>{t("Reload")}</button>
        </div>
      </div>
    </div>
  );
}
