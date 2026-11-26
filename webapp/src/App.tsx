import { useEffect, useRef, useState } from "react";
import { AnimatePresence, motion } from "motion/react";
import {
  LayoutDashboard, ChartLine, Users, KeyRound, MessageSquare,
  Globe, Settings, LogOut,
} from "lucide-react";
import { api, login, wantsRemember, setRemember as setRememberPref } from "./api";
import { t, setLocale, getLocale, detectLocale, LOCALES, type Locale } from "./i18n";
import { ToastHost, useToasts } from "./components";
import { DashboardPage } from "./pages/Dashboard";
import { UsagePage } from "./pages/Usage";
import { AccountsPage } from "./pages/Accounts";
import { ApiKeysPage } from "./pages/ApiKeys";
import { ConversationsPage } from "./pages/Conversations";
import { ProxiesPage } from "./pages/Proxies";
import { SettingsPage } from "./pages/Settings";

const NAV = [
  { id: "dashboard", icon: LayoutDashboard, label: "Dashboard" },
  { id: "usage", icon: ChartLine, label: "Usage" },
  { id: "accounts", icon: Users, label: "Accounts" },
  { id: "apikeys", icon: KeyRound, label: "API Keys" },
  { id: "conversations", icon: MessageSquare, label: "Conversations" },
  { id: "proxies", icon: Globe, label: "Proxy Pool" },
  { id: "settings", icon: Settings, label: "Settings" },
] as const;

type PageId = (typeof NAV)[number]["id"];
type AuthState = "checking" | "login" | "change-password" | "console";

export default function App() {
  const [auth, setAuth] = useState<AuthState>("checking");
  const [page, setPage] = useState<PageId>("dashboard");
  const { toasts, push, dismiss } = useToasts();
  const [locale, setLocaleState] = useState<Locale>(getLocale());

  useEffect(() => {
    const l = detectLocale();
    setLocale(l);
    setLocaleState(l);
  }, []);

  useEffect(() => {
    let active = true;
    api("/api/admin/session")
      .then((session) => {
        if (!active) return;
        if (session?.authenticated !== true) setAuth("login");
        else setAuth(session.must_change_password === true ? "change-password" : "console");
      })
      .catch(() => { if (active) setAuth("login"); });
    return () => { active = false; };
  }, []);

  if (auth === "checking") return <p role="status">{t("Loading")}</p>;

  if (auth !== "console") {
    return (
      <LoginScreen
        key={auth}
        mustChange={auth === "change-password"}
        setAuth={setAuth}
        push={push}
        toasts={toasts}
        dismiss={dismiss}
        locale={locale}
        onLocale={(l) => {
          setLocale(l);
          setLocaleState(l);
        }}
      />
    );
  }

  return (
    <div className="app">
      <div className="sidebar">
        <div className="logo">
          <span className="logo-mark" aria-hidden="true"><span /><span /><span /><span /></span>
          <span className="logo-text">M365 Copilot2API</span>
        </div>
        <div className="nav-label">{t("Navigation")}</div>
        <nav className="nav" aria-label={t("Navigation")}>
          {NAV.map((n) => (
            <button key={n.id} className={page === n.id ? "active" : ""} onClick={() => setPage(n.id)} aria-current={page === n.id ? "page" : undefined} title={t(n.label)}>
              <n.icon size={16} strokeWidth={2} aria-hidden="true" />
              <span>{t(n.label)}</span>
            </button>
          ))}
        </nav>
        <div className="sidebar-foot" id="sidebarVersion">dev</div>
      </div>

      <div className="main">
        <div className="topbar">
          <h1>{t(NAV.find((n) => n.id === page)!.label)}</h1>
          <div className="topbar-right">
            <span className="topbar-status" style={{ color: "var(--muted)" }}>
              <span className="status-dot" /> {t("Running")}
            </span>
            <select
              className="topbar-locale"
              value={locale}
              onChange={(e) => {
                const l = e.target.value as Locale;
                setLocale(l);
                setLocaleState(l);
              }}
              aria-label={t("Language")}
              style={{ background: "transparent", border: "1px solid var(--line)", borderRadius: 8, padding: "4px 8px", fontSize: 12, color: "var(--text)" }}
            >
              {LOCALES.map((l) => (<option key={l.id} value={l.id}>{l.label}</option>))}
            </select>
            <button className="btn btn-sm logout-btn" onClick={async () => {
              await api("/api/admin/logout", { method: "POST" }).catch(() => {});
              try { sessionStorage.clear(); } catch {}
              setAuth("login");
            }}>
              <LogOut size={13} /> {t("Log out")}
            </button>
          </div>
        </div>

        <div className="content">
          <AnimatePresence mode="wait">
            <motion.div
              key={page}
              initial={{ opacity: 0, y: 6 }}
              animate={{ opacity: 1, y: 0 }}
              exit={{ opacity: 0, y: -4 }}
              transition={{ duration: 0.16, ease: [0.23, 1, 0.32, 1] }}
            >
              {page === "dashboard" && <DashboardPage push={push} nav={setPage} />}
              {page === "usage" && <UsagePage push={push} />}
              {page === "accounts" && <AccountsPage push={push} />}
              {page === "apikeys" && <ApiKeysPage push={push} />}
              {page === "conversations" && <ConversationsPage push={push} />}
              {page === "proxies" && <ProxiesPage push={push} />}
              {page === "settings" && <SettingsPage push={push} />}
            </motion.div>
          </AnimatePresence>
        </div>
      </div>

      <ToastHost toasts={toasts} dismiss={dismiss} />
    </div>
  );
}

function LoginScreen({
  mustChange,
  setAuth,
  push,
  toasts,
  dismiss,
  locale,
  onLocale,
}: {
  mustChange: boolean;
  setAuth: (auth: Exclude<AuthState, "checking">) => void;
  push: (m: string, k?: "success" | "error" | "info") => void;
  toasts: { id: number; message: string; kind: "success" | "error" | "info" }[];
  dismiss: (id: number) => void;
  locale: Locale;
  onLocale: (l: Locale) => void;
}) {
  const [pwd, setPwd] = useState("");
  const [busy, setBusy] = useState(false);
  const [changeError, setChangeError] = useState("");
  const [remember, setRemember] = useState(wantsRemember());
  const pwdRef = useRef<HTMLInputElement>(null);
  const passwordLabel = t(mustChange ? "Current password" : "Password");
  return (
    <div className="app" style={{ display: "grid", placeItems: "center", minHeight: "100vh" }}>
      <motion.div
        initial={{ opacity: 0, y: 10, scale: 0.98 }}
        animate={{ opacity: 1, y: 0, scale: 1 }}
        transition={{ duration: 0.26, ease: [0.23, 1, 0.32, 1] }}
        className="card"
        style={{ width: "min(400px, calc(100vw - 32px))", padding: 28 }}
      >
        <div style={{ display: "flex", alignItems: "center", gap: 10, justifyContent: "center", marginBottom: 6 }}>
          <span className="logo-mark" aria-hidden="true"><span /><span /><span /><span /></span>
          <span style={{ fontSize: 18, fontWeight: 700, letterSpacing: "-0.02em" }}>M365 Copilot2API</span>
        </div>
        <h1 style={{ textAlign: "center", color: "var(--muted)", fontSize: 13, margin: "0 0 18px" }}>
          {t(mustChange ? "Change your password to continue" : "Administrator Login")}
        </h1>
        <form
          method="post"
          onSubmit={async (e) => {
            e.preventDefault();
            setBusy(true);
            try {
              if (mustChange) {
                setChangeError("");
                const fields = new FormData(e.currentTarget);
                const newPassword = fields.get("new-password");
                if (newPassword !== fields.get("confirm-password")) {
                  setChangeError(t("The new passwords do not match"));
                  return;
                }
                await api("/api/admin/change-password", {
                  method: "POST",
                  body: JSON.stringify({ current_password: pwd, new_password: newPassword }),
                });
                setAuth("login");
                push(t("Password changed. Sign in with your new password."), "success");
              } else {
                setRememberPref(remember);
                const session = await login(pwd);
                if (session.must_change_password === true) setAuth("change-password");
                else {
                  setAuth("console");
                  push(t("Login successful"), "success");
                }
              }
            } catch (err) {
              const message = err instanceof Error ? err.message : String(err);
              if (mustChange) setChangeError(message);
              else push(message === "admin_login_locked" ? t("Too many failed attempts, try again later") : message, "error");
            } finally {
              setBusy(false);
            }
          }}
        >
          <input
            ref={pwdRef}
            type="password"
            value={pwd}
            onChange={(e) => setPwd(e.target.value)}
            onAnimationStart={(e) => {
              if (e.animationName === "onAutoFillStart") setPwd(pwdRef.current?.value ?? "");
            }}
            aria-label={passwordLabel}
            placeholder={passwordLabel}
            autoFocus
            required
            autoComplete="current-password"
            className="form-input"
            style={{ marginBottom: 12 }}
          />
          {mustChange ? (
            <>
              <input
                name="new-password"
                type="password"
                aria-label={t("New password")}
                placeholder={t("New password")}
                autoComplete="new-password"
                required
                className="form-input"
                style={{ marginBottom: 12 }}
              />
              <input
                name="confirm-password"
                type="password"
                aria-label={t("Confirm new password")}
                placeholder={t("Confirm new password")}
                autoComplete="new-password"
                required
                className="form-input"
                style={{ marginBottom: 12 }}
              />
              {changeError && <p role="alert" style={{ color: "var(--red)" }}>{changeError}</p>}
            </>
          ) : (
            <label style={{ display: "flex", alignItems: "center", gap: 7, fontSize: 12, color: "var(--muted)", marginBottom: 14 }}>
              <input type="checkbox" checked={remember} onChange={(e) => setRemember(e.target.checked)} />
              {t("Remember me for 30 days")}
            </label>
          )}
          <button type="submit" className="login-submit" disabled={busy || !pwd}>
            {busy ? "…" : <><KeyRound size={15} /> {t(mustChange ? "Change password" : "Sign in")}</>}
          </button>
        </form>
        <div style={{ marginTop: 14, display: "flex", justifyContent: "center" }}>
          <select
            value={locale}
            onChange={(e) => onLocale(e.target.value as Locale)}
            aria-label={t("Language")}
            style={{ background: "transparent", border: "1px solid var(--line)", borderRadius: 8, padding: "5px 8px", fontSize: 12, color: "var(--muted)" }}
          >
            {LOCALES.map((l) => (<option key={l.id} value={l.id}>{l.label}</option>))}
          </select>
        </div>
      </motion.div>
      <ToastHost toasts={toasts} dismiss={dismiss} />
    </div>
  );
}
