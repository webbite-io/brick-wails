// Setup window: startup routing + the onboarding wizard (the graphical
// counterpart of brick-cli's interactive setup). The window starts hidden:
// on load this routes, and a fully configured machine goes straight to
// syncing without ever showing it. Anything needing the user shows the
// window. The Go side emits "setup:open" (tray "Set Up Brick", popover
// buttons, or an expired session) to run the flow again.

import { Events } from "@wailsio/runtime";
import { OnboardingService } from "../bindings/github.com/webbite-io/brick-wails";
import type { Route, ScopeInfo } from "../bindings/github.com/webbite-io/brick-wails/internal/onboarding/models";
import {
  ACCESS_OPTIONS,
  CAMERA_UPLOADS,
  CONFLICT_OPTIONS,
  describeError,
  folderOptions,
  needsWindow,
  presentable,
  progressDots,
  remoteRootOptions,
  scopeChoice,
  scopeOptions,
  screenForRoute,
  type Icon,
  type Option,
  type Screen,
  type WizardStep,
} from "./wizard";

const panelEl = document.getElementById("startup-panel")! as HTMLElement;
const spinnerEl = document.getElementById("stage-spinner")! as HTMLSpanElement;
const iconEl = document.getElementById("stage-icon")! as HTMLSpanElement;
const titleEl = document.getElementById("stage-title")! as HTMLParagraphElement;
const messageEl = document.getElementById("stage-message")! as HTMLParagraphElement;
const detailEl = document.getElementById("stage-detail")! as HTMLParagraphElement;
const progressEl = document.getElementById("wizard-progress")! as HTMLElement;
const bodyEl = document.getElementById("step-body")! as HTMLElement;
const actionsEl = document.getElementById("startup-actions")! as HTMLElement;
const primaryBtn = document.getElementById("primary-btn")! as HTMLButtonElement;
const secondaryBtn = document.getElementById("secondary-btn")! as HTMLButtonElement;

let home = "";
// Whether the remote-access step offers to start Brick at login (Linux,
// macOS, and Windows outside a dev build).
let canStartAtLogin = false;

// --- rendering helpers ---

interface Action {
  label: string;
  onClick: () => void;
  cta?: boolean;
  // A chevron marks the step buttons: "Back" points back, "Next" points on.
  icon?: "prev" | "next";
}

function render(s: Screen) {
  const icon: Icon = s.icon;
  spinnerEl.classList.toggle("hidden", icon !== "spinner");
  iconEl.classList.toggle("visible", icon !== "spinner");
  iconEl.classList.remove("icon-ok", "icon-error", "icon-warn");
  iconEl.textContent = icon === "ok" ? "✓" : icon === "spinner" ? "" : "!";
  if (icon !== "spinner") iconEl.classList.add(`icon-${icon}`);
  titleEl.textContent = s.title;
  // Backend copy reaches the window unfiltered, so drop anything that is a raw
  // payload rather than a sentence (see presentable).
  messageEl.textContent = presentable(s.message);
  const detail = presentable(s.detail);
  detailEl.textContent = detail;
  detailEl.classList.toggle("visible", !!detail);
}

// reveal shows the panel contents once a screen is laid out. boot() hides them
// again while it routes, so an already-visible window stays dark instead of
// flashing the previous screen (see .startup-panel:not(.ready) in startup.css).
function reveal() {
  panelEl.classList.add("ready");
}

// setWelcomeMode switches the panel between the plain welcome screen and the
// wizard layout. Re-entering welcome replays the intro: dropping the class and
// reading a layout property restarts the CSS animations.
function setWelcomeMode(on: boolean) {
  panelEl.classList.remove("welcome");
  if (!on) return;
  void panelEl.offsetWidth;
  panelEl.classList.add("welcome");
}

function busy(title: string, message = "") {
  setWelcomeMode(false);
  render({ icon: "spinner", title, message });
  setActions();
  bodyEl.innerHTML = "";
}

// chevron draws the arrow on the step buttons. Drawn rather than typed: "<"
// and ">" sit on the text baseline and read as punctuation.
function chevron(dir: "prev" | "next"): SVGSVGElement {
  const ns = "http://www.w3.org/2000/svg";
  const svg = document.createElementNS(ns, "svg");
  svg.setAttribute("class", "chevron");
  svg.setAttribute("viewBox", "0 0 24 24");
  svg.setAttribute("aria-hidden", "true");
  const arrow = document.createElementNS(ns, "polyline");
  arrow.setAttribute("points", dir === "prev" ? "15 18 9 12 15 6" : "9 18 15 12 9 6");
  svg.appendChild(arrow);
  return svg;
}

function applyButton(btn: HTMLButtonElement, a: Action | undefined, variant: "primary" | "quiet") {
  if (!a) {
    btn.onclick = null;
    btn.replaceChildren();
    btn.classList.remove("visible", "btn-cta", "btn-primary", "btn-quiet");
    return;
  }
  const label = document.createElement("span");
  label.textContent = a.label;
  if (a.icon === "prev") btn.replaceChildren(chevron("prev"), label);
  else if (a.icon === "next") btn.replaceChildren(label, chevron("next"));
  else btn.replaceChildren(label);
  btn.onclick = a.onClick;
  btn.classList.toggle("btn-primary", variant === "primary");
  btn.classList.toggle("btn-quiet", variant === "quiet");
  btn.classList.toggle("btn-cta", !!a.cta);
  btn.classList.add("visible");
}

function setActions(primary?: Action, secondary?: Action) {
  applyButton(primaryBtn, primary, "primary");
  applyButton(secondaryBtn, secondary, "quiet");
  // A step pair sits side by side, Back on the left. Everything else — a lone
  // "Log in", or "Try again" over "Not now" — keeps stacking.
  actionsEl.classList.toggle("nav", !!primary && secondary?.icon === "prev");
}

// --- step history ---
//
// Once past login the wizard can be walked backwards: each step that moves on
// remembers how to redraw itself, and Back replays the screen on top of the
// stack. A step the user returns to saves its answer again on the way forward,
// and the services overwrite what the first pass wrote (Flow.SetRemoteAccess
// replaces the root it added, ConfirmSyncFolder the sync folder, and so on).

type StepFn = () => void;

const history: StepFn[] = [];

// remember records the screen being left, so Back can return to it. Steps call
// it only when they actually move on — not when they redraw themselves with an
// error, and not when a native dialog is cancelled.
function remember(step: StepFn) {
  history.push(step);
}

// backAction is the Back button for the current screen, or nothing on the
// first step of the wizard.
function backAction(): Action | undefined {
  if (!history.length) return undefined;
  return {
    label: "Back",
    cta: true,
    icon: "prev",
    onClick: () => history.pop()?.(),
  };
}

// setProgress draws the dot bar under the tagline for the wizard step now on
// screen; null takes it away (welcome, login, errors — anything that isn't a
// walk through the wizard).
function setProgress(step: WizardStep | null) {
  const dots = progressDots(step);
  progressEl.innerHTML = "";
  for (const done of dots) {
    const dot = document.createElement("span");
    dot.className = done ? "dot done" : "dot";
    progressEl.appendChild(dot);
  }
  progressEl.setAttribute("aria-valuenow", String(dots.filter(Boolean).length));
  progressEl.setAttribute("aria-valuemax", String(dots.length));
  progressEl.classList.toggle("visible", dots.length > 0);
}

interface Radios {
  value: () => string;
  // setEnabled greys the rows out and makes them inert, for a group that is
  // still worth showing but no longer answerable (see remoteStep).
  setEnabled: (on: boolean) => void;
}

// radioGroup renders options as radio rows; inline puts them side by side in
// one row, for a short choice like an access level.
function radioGroup(
  name: string,
  options: Option[],
  selected?: string,
  onChange?: (v: string) => void,
  inline = false,
): Radios {
  const group = document.createElement("div");
  if (inline) group.className = "option-row";
  else group.style.display = "contents";
  for (const [i, o] of options.entries()) {
    const label = document.createElement("label");
    label.className = "option";
    const input = document.createElement("input");
    input.type = "radio";
    input.name = name;
    input.value = o.value;
    input.checked = selected ? o.value === selected : i === 0;
    input.onchange = () => onChange?.(o.value);
    const text = document.createElement("span");
    text.textContent = o.label;
    if (o.hint) {
      const hint = document.createElement("span");
      hint.className = "option-hint";
      hint.textContent = o.hint;
      text.appendChild(hint);
    }
    label.append(input, text);
    group.appendChild(label);
  }
  bodyEl.appendChild(group);
  return {
    value: () => group.querySelector<HTMLInputElement>("input:checked")?.value ?? "",
    setEnabled: (on) => {
      for (const row of group.querySelectorAll<HTMLElement>(".option")) row.classList.toggle("disabled", !on);
      for (const input of group.querySelectorAll<HTMLInputElement>("input")) input.disabled = !on;
    },
  };
}

// checkboxGroup renders a plain, tight list rather than the boxed rows of
// radioGroup: an account's folder list can run long, and the boxes would push
// the buttons off the bottom of the window.
function checkboxGroup(options: string[], checked: string[]): () => string[] {
  const group = document.createElement("div");
  group.className = "check-list";
  for (const name of options) {
    const label = document.createElement("label");
    label.className = "check-row";
    const input = document.createElement("input");
    input.type = "checkbox";
    input.value = name;
    input.checked = checked.includes(name);
    const text = document.createElement("span");
    text.textContent = name;
    label.append(input, text);
    group.appendChild(label);
  }
  bodyEl.appendChild(group);
  return () => Array.from(group.querySelectorAll<HTMLInputElement>("input:checked")).map((i) => i.value);
}

// checkboxOption renders one checkbox in the boxed row radioGroup uses, for a
// yes/no setting that sits alongside radio questions.
function checkboxOption(label: string, checked: boolean): HTMLInputElement {
  const row = document.createElement("label");
  row.className = "option";
  const input = document.createElement("input");
  input.type = "checkbox";
  input.checked = checked;
  const text = document.createElement("span");
  text.textContent = label;
  row.append(input, text);
  bodyEl.appendChild(row);
  return input;
}

function stepLabel(text: string): HTMLParagraphElement {
  const p = document.createElement("p");
  p.className = "step-label";
  p.textContent = text;
  bodyEl.appendChild(p);
  return p;
}

function fieldError(text: string) {
  const p = document.createElement("p");
  p.className = "field-error";
  p.textContent = text;
  bodyEl.appendChild(p);
}

function link(text: string, onClick: () => void) {
  const b = document.createElement("button");
  b.className = "link";
  b.textContent = text;
  b.onclick = onClick;
  bodyEl.appendChild(b);
}

async function showWindow() {
  await OnboardingService.ShowWindow().catch(console.error);
}

// hideWindow blanks the panel and lets it paint before hiding, so the frame
// the webview keeps for the next show is the dark background, not this screen.
async function hideWindow() {
  panelEl.classList.remove("ready");
  await new Promise(requestAnimationFrame);
  await OnboardingService.HideWindow().catch(console.error);
}

// --- routing ---

let generation = 0; // bumps on every restart so stale async steps bail out

async function boot() {
  const gen = ++generation;
  panelEl.classList.remove("ready");
  busy("Starting Brick…");
  setProgress(null);
  history.length = 0;
  home = await OnboardingService.HomeDir().catch(() => "");
  canStartAtLogin = await OnboardingService.StartAtLoginSupported().catch(() => false);
  const route = await OnboardingService.Route();
  if (gen !== generation) return;
  await handleRoute(route);
}

async function reroute() {
  const gen = generation;
  busy("Checking Brick…");
  const route = await OnboardingService.Route();
  if (gen !== generation) return;
  await handleRoute(route);
}

async function handleRoute(route: Route) {
  if (route.step === "ready") {
    await startSync(false);
    return;
  }
  // The bar belongs to the wizard: it appears with the sync-folder step
  // (folderStep) and is gone on welcome, login and the error screens.
  setProgress(null);
  bodyEl.innerHTML = "";
  render(screenForRoute(route));
  setWelcomeMode(route.step === "welcome");
  // Welcome is laid out before the window appears, so its first painted frame
  // is the finished screen with the intro still to play.
  if (route.step === "welcome") setActions({ label: "Log in", onClick: () => void doLogin(), cta: true });
  reveal();
  if (needsWindow(route.step)) await showWindow();

  switch (route.step) {
    case "welcome":
      break; // laid out above
    case "login":
      setActions(
        { label: "Log in again", onClick: () => void doLogin(), cta: true },
        { label: "Not now", onClick: () => void hideWindow() },
      );
      break;
    case "account":
      await accountStep();
      break;
    case "folder":
      await folderStep();
      break;
    case "locked":
    case "connect-error":
    default:
      setActions({ label: "Retry", onClick: () => void reroute(), cta: true }, { label: "Close", onClick: () => void hideWindow() });
      break;
  }
}

async function startSync(fromWizard: boolean) {
  busy("Starting Brick…", "Starting to sync your files…");
  reveal();
  // Finishing hands the wizard's decisions (first sync, conflict mode) to the
  // runner and ends the session, so it waits until the user commits: up to
  // here every step is still open to a Back.
  if (fromWizard) await OnboardingService.FinishOnboarding();
  const res = await OnboardingService.StartSync();
  if (res.ok) {
    render({ icon: "ok", title: "Brick is syncing", message: "" });
    if (fromWizard) await new Promise((r) => setTimeout(r, 600));
    await hideWindow();
    return;
  }
  await handleRoute({ step: res.step ?? "connect-error", firstRun: false, message: res.message ?? "", detail: undefined } as Route);
}

// --- login ---

async function doLogin() {
  busy("Opening browser for login…");
  let url: string;
  try {
    url = await OnboardingService.BeginLogin();
  } catch (err) {
    render({ icon: "error", title: "Login failed", message: describeError(err) });
    setActions({ label: "Try again", onClick: () => void doLogin(), cta: true });
    return;
  }
  render({ icon: "spinner", title: "Waiting for authorization…", message: "Complete the login in your browser. If the browser did not open, use the link below." });
  bodyEl.innerHTML = "";
  link("Open the login page again", () => void OnboardingService.OpenURL(url));
  setActions(undefined, {
    label: "Cancel",
    onClick: () => void OnboardingService.CancelLogin(),
  });

  try {
    const res = await OnboardingService.AwaitLogin();
    render({ icon: "ok", title: res?.greeting ?? "Login successful 🎉", message: "" });
    bodyEl.innerHTML = "";
    history.length = 0; // the wizard starts here: there is nothing behind it
    await new Promise((r) => setTimeout(r, 700));
    await reroute();
  } catch (err) {
    render({ icon: "error", title: "Login did not complete", message: describeError(err) });
    bodyEl.innerHTML = "";
    setActions({ label: "Try again", onClick: () => void doLogin(), cta: true }, { label: "Not now", onClick: () => void hideWindow() });
  }
}

// --- account ---

async function accountStep() {
  const accounts = (await OnboardingService.Accounts()) ?? [];
  stepLabel("Select an account");
  const account = radioGroup("account", accounts.map((a) => ({ value: a.id, label: a.name })));
  setActions({
    label: "Next",
    cta: true,
    icon: "next",
    onClick: async () => {
      try {
        await OnboardingService.SelectAccount(account.value());
        remember(() => void accountStep());
        await reroute();
      } catch (err) {
        fieldError(describeError(err));
      }
    },
  });
}

// --- sync folder (promptForSyncFolder) ---

async function folderStep(error?: string) {
  const def = await OnboardingService.DefaultSyncFolder();
  render({ icon: "ok", title: "Sync folder", message: "Please choose a sync folder." });
  setProgress("folder");
  bodyEl.innerHTML = "";
  stepLabel("Choose a sync folder");
  const folder = radioGroup("folder", folderOptions(def, home));
  if (error) fieldError(error);
  setActions(
    {
      label: "Next",
      cta: true,
      icon: "next",
      onClick: async () => {
        if (folder.value() === "default") {
          await chooseFolder(def);
          return;
        }
        const picked = await OnboardingService.PickDirectory(home, "Pick a folder to sync");
        if (picked) await chooseFolder(picked); // cancelled: stay here
      },
    },
    backAction(),
  );
}

async function chooseFolder(path: string) {
  try {
    const choice = await OnboardingService.ChooseSyncFolder(path);
    if (choice?.hasFiles) {
      remember(() => void folderStep());
      conflictStep(choice.display);
      return;
    }
    await OnboardingService.ConfirmSyncFolder("");
    remember(() => void folderStep());
    await connectStep();
  } catch (err) {
    await folderStep(describeError(err));
  }
}

// --- conflicts (promptConflictMode) ---

function conflictStep(display: string) {
  render({
    icon: "warn",
    title: "Conflict resolution",
    message: `${display} contains files. How should possible conflicts be handled on first sync?`,
  });
  setProgress("conflict");
  bodyEl.innerHTML = "";
  const conflict = radioGroup("conflict", CONFLICT_OPTIONS);
  setActions(
    {
      label: "Next",
      cta: true,
      icon: "next",
      onClick: async () => {
        try {
          await OnboardingService.ConfirmSyncFolder(conflict.value());
          remember(() => conflictStep(display));
          await connectStep();
        } catch (err) {
          fieldError(describeError(err));
        }
      },
    },
    backAction(),
  );
}

// --- connect + scope (runSyncScopeOnboarding) ---

async function connectStep() {
  busy("Connecting to Brick…", "Fetching quota and folder details for selective sync.");
  let info: ScopeInfo | null;
  try {
    info = await OnboardingService.Connect();
  } catch (err) {
    render({ icon: "error", title: "Can't reach Brick", message: describeError(err) });
    setActions({ label: "Retry", onClick: () => void connectStep(), cta: true });
    return;
  }
  if (info?.showScope) {
    scopeStep(info);
  } else if (info?.showRemote) {
    await firstRemoteStep();
  } else {
    doneStep();
  }
}

// choice is what the user picked last time through, so Back returns to it
// rather than to the default.
function scopeStep(info: ScopeInfo, choice?: string) {
  render({ icon: "ok", title: "Sync scope", message: "One last decision to make:" });
  setProgress("scope");
  bodyEl.innerHTML = "";
  let picking = false;
  const folders = info.folders ?? [];
  const excluded = info.alreadyExcluded ?? [];
  // The list is phrased as what to sync, so a tick means "sync this" and the
  // backend gets the unticked ones (it takes exclusions, like brick-cli).
  let getSelected: () => string[] = () => folders;
  // With nothing left out yet, the list starts out ticking every folder but
  // Camera Uploads, like brick-cli's.
  const unticked = excluded.length ? excluded : [CAMERA_UPLOADS];
  const listFolders = () => {
    if (picking) return;
    picking = true;
    stepLabel("Select folders to sync");
    getSelected = checkboxGroup(
      folders,
      folders.filter((f) => !unticked.includes(f)),
    );
  };
  // An account that already leaves out other folders — including one the
  // user has just walked back into this step to change — opens on the list,
  // showing what is synced today rather than resetting to the default.
  const selected = choice ?? scopeChoice(excluded, info.hasCameraUploads);
  const scope = radioGroup("scope", scopeOptions(info.totalHuman, info.hasCameraUploads), selected, (v) => {
    if (v === "pick") listFolders();
  });
  if (selected === "pick") listFolders();
  setActions(
    {
      label: "Next",
      cta: true,
      icon: "next",
      onClick: async () => {
        try {
          const picked = scope.value();
          let drop: string[];
          if (picked === "allButCamera") {
            drop = [CAMERA_UPLOADS];
            await OnboardingService.SetSyncScopeExceptCameraUploads();
          } else {
            const all = picked === "all";
            const keep = getSelected();
            drop = all ? [] : folders.filter((f) => !keep.includes(f));
            await OnboardingService.SetSyncScope(all, drop);
          }
          remember(() => scopeStep({ ...info, alreadyExcluded: drop }, picked));
          await firstRemoteStep();
        } catch (err) {
          fieldError(describeError(err));
        }
      },
    },
    backAction(),
  );
}

// --- remote control (promptForRemoteControl) ---

// firstRemoteStep enters the remote-control step from the one before it, with
// "Start at login" showing the current setting — on for a fresh install.
async function firstRemoteStep() {
  const startAtLogin = canStartAtLogin ? await OnboardingService.StartAtLogin().catch(() => true) : true;
  remoteStep(undefined, true, true, startAtLogin);
}

// enabled, readOnly and startAtLogin are what the user said last time
// through, so Back returns to their choices rather than to the defaults.
function remoteStep(custom?: string, enabled = true, readOnly = true, startAtLogin = true) {
  render({ icon: "ok", title: "Remote Control", message: "Do you want to remotely access files on this device via Brick?" });
  setProgress("remote");
  bodyEl.innerHTML = "";
  const enableBox = checkboxOption("Enable", enabled);
  // Read-Only is the CLI's default access level, and the one the tray's
  // per-root menu starts on.
  const access = radioGroup("access", ACCESS_OPTIONS, readOnly ? "ro" : "rw", undefined, true);
  const rootLabel = stepLabel("Which folder should be accessible remotely?");
  const roots = radioGroup("root", remoteRootOptions(home, custom), custom ? "custom" : "home");
  // Unticking leaves the rest of the step on screen, greyed out and inert: it
  // answers a question the user has just declined, and taking the rows away
  // would make the step jump around as they change their mind.
  const enableRest = (on: boolean) => {
    access.setEnabled(on);
    rootLabel.classList.toggle("disabled", !on);
    roots.setEnabled(on);
  };
  enableBox.onchange = () => enableRest(enableBox.checked);
  enableRest(enabled); // Back into a declined step lands unticked
  // Not a remote-control question, but this is the last step that asks
  // anything. Ticked or not, Next applies it, and the tray's own
  // "Start at Login" item follows.
  let loginBox: HTMLInputElement | null = null;
  if (canStartAtLogin) {
    stepLabel("Autostart");
    loginBox = checkboxOption("Start at login", startAtLogin);
  }
  const wantsLoginStart = () => loginBox?.checked ?? startAtLogin;
  const wantsReadOnly = () => access.value() !== "rw";
  setActions(
    {
      label: "Next",
      cta: true,
      icon: "next",
      onClick: async () => {
        try {
          if (!enableBox.checked) {
            await OnboardingService.SetRemoteAccess(false, "", true);
          } else if (roots.value() === "custom") {
            const picked = custom || (await OnboardingService.PickDirectory("/", "Pick a folder to expose remotely"));
            if (!picked) return; // cancelled: stay
            if (!custom) {
              remoteStep(picked, true, wantsReadOnly(), wantsLoginStart()); // show the choice before saving
              return;
            }
            await OnboardingService.SetRemoteAccess(true, picked, wantsReadOnly());
          } else {
            await OnboardingService.SetRemoteAccess(true, home, wantsReadOnly());
          }
          if (loginBox) await OnboardingService.SetStartAtLogin(loginBox.checked);
          remember(() => remoteStep(custom, enableBox.checked, wantsReadOnly(), wantsLoginStart()));
          doneStep();
        } catch (err) {
          fieldError(describeError(err));
        }
      },
    },
    backAction(),
  );
}

// --- done ---

// doneStep only shows the summary; the wizard is closed off in startSync, so
// Back from here still leads to a step that can be answered again.
function doneStep() {
  bodyEl.innerHTML = "";
  render({ icon: "ok", title: "Done and ready to go!", message: "Brick will now keep your sync folder up to date." });
  setProgress("done");
  setActions({ label: "Start syncing", cta: true, onClick: () => void startSync(true) }, backAction());
}

// --- entry ---

Events.On("setup:open", () => void boot());
void boot().catch((err) => {
  render({ icon: "error", title: "Brick setup", message: describeError(err) });
  reveal();
  void showWindow();
  setActions({ label: "Retry", onClick: () => void boot(), cta: true });
});
