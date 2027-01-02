import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import i18n from "../i18n";
import type { CloudFile, MigrationConfig } from "../types";
import { configureApiClient } from "../utils/apiClient";
import { FileBrowser } from "./FileBrowser";

globalThis.IS_REACT_ACT_ENVIRONMENT = true;

const apiFetch = vi.fn();

const credentials: MigrationConfig = {
  source_url: "https://source.example.test",
  source_username: "source-user",
  source_password: "source-password",
  source_refresh_token: "",
  source_token_expires_in: 0,
  target_url: "https://target.example.test",
  target_username: "target-user",
  target_password: "target-password",
  target_refresh_token: "",
  target_token_expires_in: 0,
  source_provider: "nextcloud",
  target_provider: "nextcloud",
};

const initialFiles: CloudFile[] = [{
  path: "/Documents",
  name: "Documents",
  size: 0,
  is_dir: true,
  hash: "",
  last_modified: "2026-01-01T00:00:00Z",
}];

const jsonResponse = (data: unknown, status = 200): Response => new Response(
  JSON.stringify(data),
  { status, headers: { "Content-Type": "application/json" } },
);

const flush = () => new Promise<void>((resolve) => setTimeout(resolve, 0));

describe("FileBrowser sync start retry", () => {
  let container: HTMLDivElement;
  let root: Root;

  beforeEach(async () => {
    await i18n.changeLanguage("en");
    vi.stubGlobal("fetch", apiFetch);
    configureApiClient({
      apiUrl: "https://api.example.test",
      getAccessToken: () => "token",
      setAccessToken: vi.fn(),
      onAuthFailure: vi.fn(),
    });
    vi.mocked(apiFetch).mockReset();
  });

  afterEach(() => {
    act(() => root?.unmount());
    container?.remove();
    vi.unstubAllGlobals();
  });

  it("retries the first pass for an already-created sync without creating another job", async () => {
    let startRequests = 0;
    vi.mocked(apiFetch).mockImplementation((url) => {
      const path = String(url);
      if (path.endsWith("/api/sync")) {
        return Promise.resolve(jsonResponse({ id: "sync-1", success: true }));
      }
      if (path.endsWith("/api/sync/sync-1/start")) {
        startRequests += 1;
        return Promise.resolve(
          startRequests === 1 ? jsonResponse({}, 503) : jsonResponse({ success: true }),
        );
      }
      return Promise.resolve(jsonResponse({ success: true, items: [] }));
    });
    const onStartSuccess = vi.fn();

    container = document.createElement("div");
    document.body.append(container);
    root = createRoot(container);
    await act(async () => {
      root.render(
        <FileBrowser
          initialFiles={initialFiles}
          credentials={credentials}
          onBack={vi.fn()}
          onStartSuccess={onStartSuccess}
        />,
      );
      await flush();
    });

    const buttonWithText = (text: string) => Array.from(container.querySelectorAll("button"))
      .find((button) => button.textContent?.trim() === text) as HTMLButtonElement;

    await act(async () => {
      buttonWithText("Continuous Sync").click();
    });

    await act(async () => {
      buttonWithText("Start transfer").click();
      await flush();
    });

    expect(vi.mocked(apiFetch).mock.calls.filter(([url]) => String(url).endsWith("/api/sync"))).toHaveLength(1);
    expect(vi.mocked(apiFetch).mock.calls.filter(([url]) => String(url).endsWith("/api/sync/sync-1/start"))).toHaveLength(1);
    expect(onStartSuccess).not.toHaveBeenCalled();

    await act(async () => {
      buttonWithText("Start transfer").click();
      await flush();
    });

    expect(vi.mocked(apiFetch).mock.calls.filter(([url]) => String(url).endsWith("/api/sync"))).toHaveLength(1);
    expect(vi.mocked(apiFetch).mock.calls.filter(([url]) => String(url).endsWith("/api/sync/sync-1/start"))).toHaveLength(2);
    expect(onStartSuccess).toHaveBeenCalledWith("sync-1", true);
  });

  it("creates a new sync after its configuration changes following a failed start", async () => {
    let createRequests = 0;
    vi.mocked(apiFetch).mockImplementation((url) => {
      const path = String(url);
      if (path.endsWith("/api/sync")) {
        createRequests += 1;
        return Promise.resolve(jsonResponse({ id: `sync-${createRequests}`, success: true }));
      }
      if (path.endsWith("/api/sync/sync-1/start")) {
        return Promise.resolve(jsonResponse({}, 503));
      }
      if (path.endsWith("/api/sync/sync-2/start")) {
        return Promise.resolve(jsonResponse({ success: true }));
      }
      return Promise.resolve(jsonResponse({ success: true, items: [] }));
    });
    const onStartSuccess = vi.fn();

    container = document.createElement("div");
    document.body.append(container);
    root = createRoot(container);
    await act(async () => {
      root.render(
        <FileBrowser
          initialFiles={initialFiles}
          credentials={credentials}
          onBack={vi.fn()}
          onStartSuccess={onStartSuccess}
        />,
      );
      await flush();
    });

    const buttonWithText = (text: string) => Array.from(container.querySelectorAll("button"))
      .find((button) => button.textContent?.trim() === text) as HTMLButtonElement;

    await act(async () => {
      buttonWithText("Continuous Sync").click();
    });
    await act(async () => {
      buttonWithText("Start transfer").click();
      await flush();
    });

    const interval = container.querySelector("select") as HTMLSelectElement;
    await act(async () => {
      interval.value = "30";
      interval.dispatchEvent(new Event("change", { bubbles: true }));
      await flush();
    });
    await act(async () => {
      buttonWithText("Start transfer").click();
      await flush();
    });

    expect(vi.mocked(apiFetch).mock.calls.filter(([url]) => String(url).endsWith("/api/sync"))).toHaveLength(2);
    expect(vi.mocked(apiFetch).mock.calls.filter(([url]) => String(url).endsWith("/api/sync/sync-1/start"))).toHaveLength(1);
    expect(vi.mocked(apiFetch).mock.calls.filter(([url]) => String(url).endsWith("/api/sync/sync-2/start"))).toHaveLength(1);
    expect(onStartSuccess).toHaveBeenCalledWith("sync-2", true);
  });

  it("does not offer calendar or contact selections for continuous sync", async () => {
    vi.mocked(apiFetch).mockResolvedValue(jsonResponse({ success: true, items: [] }));

    container = document.createElement("div");
    document.body.append(container);
    root = createRoot(container);
    await act(async () => {
      root.render(
        <FileBrowser
          initialFiles={initialFiles}
          credentials={credentials}
          onBack={vi.fn()}
          onStartSuccess={vi.fn()}
        />,
      );
      await flush();
    });

    const syncButton = Array.from(container.querySelectorAll("button"))
      .find((button) => button.textContent?.trim() === "Continuous Sync") as HTMLButtonElement;
    await act(async () => {
      syncButton.click();
    });

    expect(container.querySelector("#calendars-tab")).toBeNull();
    expect(container.querySelector("#contacts-tab")).toBeNull();
  });
});

describe("FileBrowser migration scheduling", () => {
  let container: HTMLDivElement;
  let root: Root;

  beforeEach(async () => {
    await i18n.changeLanguage("en");
    vi.stubGlobal("fetch", apiFetch);
    configureApiClient({
      apiUrl: "https://api.example.test",
      getAccessToken: () => "token",
      setAccessToken: vi.fn(),
      onAuthFailure: vi.fn(),
    });
    vi.mocked(apiFetch).mockReset();
  });

  afterEach(() => {
    act(() => root?.unmount());
    container?.remove();
    vi.unstubAllGlobals();
  });

  it("does not start a migration when scheduling is enabled without a start time", async () => {
    vi.mocked(apiFetch).mockImplementation(() => (
      Promise.resolve(jsonResponse({ success: true, items: [] }))
    ));
    container = document.createElement("div");
    document.body.append(container);
    root = createRoot(container);
    await act(async () => {
      root.render(
        <FileBrowser
          initialFiles={initialFiles}
          credentials={credentials}
          onBack={vi.fn()}
          onStartSuccess={vi.fn()}
        />,
      );
      await flush();
    });

    const scheduleCheckbox = container.querySelector(
      'input[type="checkbox"][aria-label="Schedule transfer for later"]',
    ) as HTMLInputElement;
    const startButton = Array.from(container.querySelectorAll("button"))
      .find((button) => button.textContent?.trim() === "Start transfer") as HTMLButtonElement;

    await act(async () => {
      scheduleCheckbox.click();
      await flush();
    });
    await act(async () => {
      startButton.click();
      await flush();
    });

    expect(container.textContent).toContain("Please select a scheduled start time.");
    expect(vi.mocked(apiFetch).mock.calls.filter(([url]) => (
      String(url).endsWith("/api/migration/start")
    ))).toHaveLength(0);
  });
});

describe("FileBrowser hierarchical file selection", () => {
  let container: HTMLDivElement;
  let root: Root;

  const privateFile: CloudFile = {
    path: "/Documents/private.txt",
    name: "private.txt",
    size: 1,
    is_dir: false,
    hash: "",
    last_modified: "2026-01-01T00:00:00Z",
  };
  const publicFile: CloudFile = {
    path: "/Documents/public.txt",
    name: "public.txt",
    size: 1,
    is_dir: false,
    hash: "",
    last_modified: "2026-01-01T00:00:00Z",
  };

  const button = (label: string) => container.querySelector(
    `button[aria-label="${label}"]`,
  ) as HTMLButtonElement;
  const row = (name: string) => Array.from(container.querySelectorAll('[role="treeitem"]'))
    .find((item) => item.textContent?.includes(name)) as HTMLDivElement;

  beforeEach(async () => {
    await i18n.changeLanguage("en");
    vi.stubGlobal("fetch", apiFetch);
    configureApiClient({
      apiUrl: "https://api.example.test",
      getAccessToken: () => "token",
      setAccessToken: vi.fn(),
      onAuthFailure: vi.fn(),
    });
    vi.mocked(apiFetch).mockReset();
  });

  afterEach(() => {
    act(() => root?.unmount());
    container?.remove();
    vi.unstubAllGlobals();
  });

  it("serializes selected siblings instead of a parent after excluding a child", async () => {
    vi.mocked(apiFetch).mockImplementation((url) => {
      const path = String(url);
      if (path.endsWith("/api/sync")) {
        return Promise.resolve(jsonResponse({ id: "sync-1", success: true }));
      }
      if (path.endsWith("/api/sync/sync-1/start")) {
        return Promise.resolve(jsonResponse({ success: true }));
      }
      return Promise.resolve(jsonResponse({ success: true, items: [privateFile, publicFile] }));
    });

    container = document.createElement("div");
    document.body.append(container);
    root = createRoot(container);
    await act(async () => {
      root.render(<FileBrowser initialFiles={initialFiles} credentials={credentials} onBack={vi.fn()} onStartSuccess={vi.fn()} />);
      await flush();
    });
    await act(async () => {
      button("Expand Documents").click();
      await flush();
    });
    await act(async () => {
      button("Select private.txt").click();
      await flush();
    });

    expect(row("Documents").getAttribute("aria-selected")).toBe("false");
    expect(row("private.txt").getAttribute("aria-selected")).toBe("false");
    expect(row("public.txt").getAttribute("aria-selected")).toBe("true");

    const syncButton = Array.from(container.querySelectorAll("button"))
      .find((item) => item.textContent?.trim() === "Continuous Sync") as HTMLButtonElement;
    const startButton = Array.from(container.querySelectorAll("button"))
      .find((item) => item.textContent?.trim() === "Start transfer") as HTMLButtonElement;
    await act(async () => {
      syncButton.click();
      await flush();
    });
    await act(async () => {
      startButton.click();
      await flush();
    });

    const syncCall = vi.mocked(apiFetch).mock.calls.find(([url]) => String(url).endsWith("/api/sync"));
    expect(JSON.parse(String(syncCall?.[1]?.body))).toMatchObject({
      selected_paths: ["/Documents/public.txt"],
    });
  });

  it("keeps newly loaded children unchecked when their folder was deselected", async () => {
    vi.mocked(apiFetch).mockResolvedValue(jsonResponse({ success: true, items: [privateFile, publicFile] }));

    container = document.createElement("div");
    document.body.append(container);
    root = createRoot(container);
    await act(async () => {
      root.render(<FileBrowser initialFiles={initialFiles} credentials={credentials} onBack={vi.fn()} onStartSuccess={vi.fn()} />);
      await flush();
    });
    await act(async () => {
      button("Select Documents").click();
      button("Expand Documents").click();
      await flush();
    });

    expect(row("Documents").getAttribute("aria-selected")).toBe("false");
    expect(row("private.txt").getAttribute("aria-selected")).toBe("false");
    expect(row("public.txt").getAttribute("aria-selected")).toBe("false");
  });

  it("selects a newly created target folder and reloads its parent", async () => {
    const created: CloudFile = { ...initialFiles[0], path: "/Backup", name: "Backup" };
    let exists = false;
    vi.mocked(apiFetch).mockImplementation((url) => {
      if (String(url).endsWith("/target/mkdir")) exists = true;
      return Promise.resolve(jsonResponse({ success: true, items: exists ? [created, publicFile] : [] }));
    });
    const click = async (label: string) => {
      const buttons = Array.from(container.querySelectorAll("button"));
      await act(async () => {
        buttons.find((item) => item.textContent?.trim() === label)?.click();
        await flush();
      });
    };

    container = document.createElement("div");
    document.body.append(container);
    root = createRoot(container);
    await act(async () => {
      root.render(<FileBrowser initialFiles={initialFiles} credentials={credentials} onBack={vi.fn()} onStartSuccess={vi.fn()} />);
      await flush();
    });
    await click("Select folder");
    await click("New folder");
    const input = container.querySelector('[role="dialog"] input') as HTMLInputElement;
    act(() => {
      Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")?.set?.call(input, "Backup");
      input.dispatchEvent(new Event("input", { bubbles: true }));
    });
    await click("Create");
    await act(flush);

    const call = vi.mocked(apiFetch).mock.calls.find(([url]) => String(url).endsWith("/target/mkdir"));
    expect(JSON.parse(String(call?.[1]?.body))).toMatchObject({ path: "/Backup", target_url: credentials.target_url });
    expect(row("Backup").getAttribute("aria-selected")).toBe("true");
    expect(row("public.txt")).toBeUndefined();
  });

  it("shows calendars and contacts tabs for onedrive source with outlook scopes only in one-time migration", async () => {
    vi.mocked(apiFetch).mockResolvedValue(jsonResponse({
      success: true,
      items: [{ path: "/cal-primary", name: "Calendar", size: 0, is_dir: true, hash: "", last_modified: "2026-01-01T00:00:00Z" }],
    }));

    container = document.createElement("div");
    document.body.append(container);
    root = createRoot(container);
    await act(async () => {
      root.render(
        <FileBrowser
          initialFiles={initialFiles}
          credentials={{
            ...credentials,
            source_provider: "onedrive",
            target_provider: "nextcloud",
            source_oauth_scopes: ["User.Read", "Files.ReadWrite.All", "Calendars.Read", "Contacts.Read"],
          }}
          onBack={vi.fn()}
          onStartSuccess={vi.fn()}
        />,
      );
      await flush();
    });

    expect(container.querySelector("#calendars-tab")).not.toBeNull();
    expect(container.querySelector("#contacts-tab")).not.toBeNull();

    const syncButton = Array.from(container.querySelectorAll("button"))
      .find((item) => item.textContent?.trim() === "Continuous Sync") as HTMLButtonElement;
    await act(async () => {
      syncButton.click();
      await flush();
    });

    expect(container.querySelector("#calendars-tab")).toBeNull();
    expect(container.querySelector("#contacts-tab")).toBeNull();
  });

  it("hides calendars and contacts tabs for a file-only onedrive connection without outlook scopes", async () => {
    vi.mocked(apiFetch).mockResolvedValue(jsonResponse({ success: true, items: [] }));

    container = document.createElement("div");
    document.body.append(container);
    root = createRoot(container);
    await act(async () => {
      root.render(
        <FileBrowser
          initialFiles={initialFiles}
          credentials={{
            ...credentials,
            source_provider: "onedrive",
            target_provider: "nextcloud",
            source_oauth_scopes: ["User.Read", "Files.ReadWrite.All"],
          }}
          onBack={vi.fn()}
          onStartSuccess={vi.fn()}
        />,
      );
      await flush();
    });

    expect(container.querySelector("#calendars-tab")).toBeNull();
    expect(container.querySelector("#contacts-tab")).toBeNull();
  });

  it("hides calendars tab when onedrive is the target provider", async () => {
    vi.mocked(apiFetch).mockResolvedValue(jsonResponse({ success: true, items: [] }));

    container = document.createElement("div");
    document.body.append(container);
    root = createRoot(container);
    await act(async () => {
      root.render(
        <FileBrowser
          initialFiles={initialFiles}
          credentials={{ ...credentials, source_provider: "nextcloud", target_provider: "onedrive" }}
          onBack={vi.fn()}
          onStartSuccess={vi.fn()}
        />,
      );
      await flush();
    });

    expect(container.querySelector("#calendars-tab")).toBeNull();
  });
});

describe("FileBrowser backup encryption", () => {
  const passphrase = "correct horse battery staple";
  let container: HTMLDivElement;
  let root: Root;
  let created: Record<string, unknown>[];
  let respond: () => Promise<Response>;
  const onStartSuccess = vi.fn();

  const button = (text: string) => Array.from(container.querySelectorAll("button")).find((candidate) => candidate.textContent?.trim() === text);
  const field = (label: string) => {
    const match = Array.from(container.querySelectorAll("label")).find((candidate) => candidate.textContent?.trim() === label);
    return (match?.control ?? null) as HTMLInputElement | null;
  };
  const acknowledgement = () => field(i18n.t("backup.acknowledgeLoss"));
  const click = async (element: HTMLElement | null | undefined) => {
    await act(async () => { element!.click(); await flush(); });
  };
  const enter = async (label: string, value: string) => {
    await act(async () => {
      Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(field(label)!, value);
      field(label)!.dispatchEvent(new Event("input", { bubbles: true }));
    });
  };
  const errorOf = (input: HTMLInputElement | null) => {
    const id = input?.getAttribute("aria-errormessage");
    return id ? document.getElementById(id)?.textContent : null;
  };
  const encryptionSwitch = () => container.querySelector<HTMLInputElement>('[role="switch"]')!;

  beforeEach(async () => {
    await i18n.changeLanguage("en");
    created = [];
    respond = () => Promise.resolve(jsonResponse({ id: "backup-1" }));
    onStartSuccess.mockReset();
    localStorage.clear();
    sessionStorage.clear();
    vi.stubGlobal("fetch", apiFetch);
    configureApiClient({ apiUrl: "https://api.example.test", getAccessToken: () => "token", setAccessToken: vi.fn(), onAuthFailure: vi.fn() });
    vi.mocked(apiFetch).mockReset().mockImplementation((url, init) => {
      if (String(url).endsWith("/api/backup")) {
        created.push(JSON.parse(String(init?.body)) as Record<string, unknown>);
        return respond();
      }
      return Promise.resolve(jsonResponse({ success: true, items: [] }));
    });
    container = document.createElement("div");
    document.body.append(container);
    root = createRoot(container);
    await act(async () => {
      root.render(
        <FileBrowser
          initialFiles={initialFiles}
          credentials={{ ...credentials, source_profile_id: "p-src", target_profile_id: "p-tgt" }}
          onBack={vi.fn()}
          onStartSuccess={onStartSuccess}
        />,
      );
      await flush();
    });
    await click(button("Scheduled Backup"));
  });

  afterEach(() => {
    act(() => root.unmount());
    container.remove();
    vi.unstubAllGlobals();
  });

  it("is on by default and asks for a complete entry before creating the job", async () => {
    expect(field("Passphrase")).not.toBeNull();
    expect(container.textContent).not.toContain(i18n.t("backup.unencryptedHint"));

    await click(button("Create backup"));
    expect(errorOf(field("Passphrase"))).toBe("Use at least 12 characters.");
    expect(document.activeElement).toBe(field("Passphrase"));

    await enter("Passphrase", "elevenchars");
    await enter("Repeat passphrase", "elevenchars");
    await click(button("Create backup"));
    expect(errorOf(field("Passphrase"))).toBe("Use at least 12 characters.");

    await enter("Passphrase", passphrase);
    await enter("Repeat passphrase", `${passphrase}x`);
    await click(button("Create backup"));
    expect(errorOf(field("Repeat passphrase"))).toBe("The two passphrases do not match.");
    expect(document.activeElement).toBe(field("Repeat passphrase"));

    await enter("Repeat passphrase", passphrase);
    await click(button("Create backup"));
    expect(errorOf(acknowledgement())).toBe(i18n.t("backup.acknowledgeLossRequired"));
    expect(document.activeElement).toBe(acknowledgement());
    expect(created).toEqual([]);

    await click(acknowledgement());
    await click(button("Create backup"));
    expect(created).toHaveLength(1);
    expect(created[0]).toMatchObject({ passphrase, passphrase_loss_acknowledged: true });
    expect(created[0]).not.toHaveProperty("unencrypted");
    expect(onStartSuccess).toHaveBeenCalledWith("backup-1", false, true);
    expect(JSON.stringify([{ ...localStorage }, { ...sessionStorage }])).not.toContain("battery");
    expect(window.location.href).not.toContain("battery");
  });

  it.each(["de", "en"])("explains what encryption does not hide (%s)", async (language) => {
    await act(async () => { await i18n.changeLanguage(language); });
    for (const key of ["visibilityTarget", "visibilityOperator", "recoveryCopyTitle", "recoveryCopy", "acknowledgeLoss"] as const) {
      const text = i18n.t(`backup.${key}`);
      expect(text).not.toContain("backup.");
      expect(container.textContent).toContain(text);
    }
  });

  it("generates a passphrase that the user can see and copy", async () => {
    const writeText = vi.fn().mockResolvedValue(undefined);
    vi.stubGlobal("navigator", { ...navigator, clipboard: { writeText } });
    await click(button("Generate passphrase"));
    const generated = field("Passphrase")!.value;
    expect(generated).toHaveLength(29);
    expect(field("Repeat passphrase")!.value).toBe(generated);
    expect(container.textContent).toContain(generated);

    await click(button("Copy passphrase"));
    expect(writeText).toHaveBeenCalledWith(generated);
    expect(container.textContent).toContain("Passphrase copied.");

    // Without HTTPS there is no clipboard, so the visible text has to do.
    vi.stubGlobal("navigator", { ...navigator, clipboard: undefined });
    await click(button("Copy passphrase"));
    expect(container.textContent).toContain(i18n.t("backup.passphraseCopyFailed"));

    await enter("Passphrase", passphrase);
    expect(container.textContent).not.toContain(generated);
  });

  it("creates an unencrypted job only after the user turned encryption off and saw the warning", async () => {
    await enter("Passphrase", passphrase);
    await click(encryptionSwitch());
    expect(field("Passphrase")).toBeNull();
    expect(container.textContent).toContain(i18n.t("backup.unencryptedTitle"));
    expect(container.textContent).toContain(i18n.t("backup.unencryptedHint"));

    await click(button("Create backup"));
    expect(created).toHaveLength(1);
    expect(created[0]).toMatchObject({ unencrypted: true });
    expect(JSON.stringify(created[0])).not.toContain("passphrase");
  });

  it("forgets the entry when encryption is turned off", async () => {
    await enter("Passphrase", passphrase);
    await click(encryptionSwitch());
    await click(encryptionSwitch());
    expect(field("Passphrase")!.value).toBe("");
  });

  it("locks the entry while the job is created and keeps it after an error", async () => {
    let finish!: (response: Response) => void;
    respond = () => new Promise((resolve) => { finish = resolve; });
    await click(button("Generate passphrase"));
    await click(acknowledgement());
    const generated = field("Passphrase")!.value;
    await click(button("Create backup"));
    expect(field("Passphrase")!.disabled).toBe(true);

    await act(async () => { finish(jsonResponse({ error_code: "BACKUP_PASSPHRASE_BUSY" }, 503)); await flush(); });
    expect(container.textContent).toContain("Try again in a moment");
    expect(field("Passphrase")!.disabled).toBe(false);
    expect(field("Passphrase")!.value).toBe(generated);
  });
});

describe("FileBrowser mail folder mapping", () => {
  let container: HTMLDivElement;
  let root: Root;

  const mailCredentials: MigrationConfig = {
    source_url: "imaps://src.example.test:993",
    source_username: "alice@example.test",
    source_password: "secret",
    source_refresh_token: "",
    source_token_expires_in: 0,
    target_url: "imaps://tgt.example.test:993",
    target_username: "bob@example.test",
    target_password: "secret",
    target_refresh_token: "",
    target_token_expires_in: 0,
    source_provider: "imap",
    target_provider: "imap",
  };

  beforeEach(async () => {
    await i18n.changeLanguage("en");
    vi.stubGlobal("fetch", apiFetch);
    configureApiClient({
      apiUrl: "https://api.example.test",
      getAccessToken: () => "token",
      setAccessToken: vi.fn(),
      onAuthFailure: vi.fn(),
    });
    vi.mocked(apiFetch).mockReset();
  });

  afterEach(() => {
    act(() => root?.unmount());
    container?.remove();
    vi.unstubAllGlobals();
  });

  it("loads special folder mapping, deselects spam and trash by default, and submits user edits", async () => {
    let startPayload: Record<string, unknown> | null = null;
    vi.mocked(apiFetch).mockImplementation(async (url, init) => {
      const path = String(url);
      if (path.endsWith("/api/migration/mail-folders")) {
        return jsonResponse({
          success: true,
          source_folders: [
            { path: "/INBOX", name: "INBOX", mailbox: "INBOX", role: "inbox" },
            { path: "/Gesendete Objekte", name: "Gesendete Objekte", mailbox: "Gesendete Objekte", special_use: "sent", role: "sent" },
            { path: "/Projects/2025", name: "2025", mailbox: "Projects.2025" },
            { path: "/Werbung", name: "Werbung", mailbox: "Werbung", special_use: "junk", role: "junk" },
            { path: "/Papierkorb", name: "Papierkorb", mailbox: "Papierkorb", role: "trash" },
          ],
          target_folders: [
            { path: "/INBOX", name: "INBOX", mailbox: "INBOX", role: "inbox" },
            { path: "/Sent Items", name: "Sent Items", mailbox: "Sent Items", special_use: "sent", role: "sent" },
            { path: "/Archive", name: "Archive", mailbox: "Archive", special_use: "archive", role: "archive" },
            { path: "/Junk", name: "Junk", mailbox: "Junk", special_use: "junk", role: "junk" },
            { path: "/Trash", name: "Trash", mailbox: "Trash", role: "trash" },
          ],
          default_mapping: {
            "/INBOX": "/INBOX",
            "/Gesendete Objekte": "/Sent Items",
            "/Projects/2025": "/Projects/2025",
            "/Werbung": "/Junk",
            "/Papierkorb": "/Trash",
          },
          default_selected: ["/INBOX", "/Gesendete Objekte", "/Projects/2025"],
        });
      }
      if (path.endsWith("/api/migration/start")) {
        startPayload = JSON.parse(String(init?.body || "{}"));
        return jsonResponse({ success: true, migration_id: "mig-mail-209" });
      }
      return jsonResponse({ success: true, items: [] });
    });

    const onStartSuccess = vi.fn();
    container = document.createElement("div");
    document.body.append(container);
    root = createRoot(container);

    await act(async () => {
      root.render(
        <FileBrowser
          initialFiles={[]}
          credentials={mailCredentials}
          onBack={vi.fn()}
          onStartSuccess={onStartSuccess}
        />,
      );
    });
    await act(async () => {
      await flush();
      await flush();
    });

    const checkboxFor = (folder: string) =>
      container.querySelector(`input[type="checkbox"][aria-label="Select folder ${folder}"]`) as HTMLInputElement;
    const selectFor = (folder: string) =>
      container.querySelector(`select[aria-label="Target folder for ${folder}"]`) as HTMLSelectElement;
    const chooseSelect = async (sel: HTMLSelectElement, value: string) => {
      await act(async () => {
        Object.getOwnPropertyDescriptor(HTMLSelectElement.prototype, "value")!.set!.call(sel, value);
        sel.dispatchEvent(new Event("change", { bubbles: true }));
      });
    };

    // Special folders matched automatically; spam and trash deselected by default.
    expect(checkboxFor("/INBOX").checked).toBe(true);
    expect(checkboxFor("/Gesendete Objekte").checked).toBe(true);
    expect(checkboxFor("/Projects/2025").checked).toBe(true);
    expect(checkboxFor("/Werbung").checked).toBe(false);
    expect(checkboxFor("/Papierkorb").checked).toBe(false);
    expect(selectFor("/Gesendete Objekte").value).toBe("/Sent Items");
    expect(selectFor("/Projects/2025").value).toBe("/Projects/2025");

    // User selects Trash and changes /Projects/2025 target to /Archive.
    await act(async () => {
      checkboxFor("/Papierkorb").click();
    });
    expect(checkboxFor("/Papierkorb").checked).toBe(true);

    await chooseSelect(selectFor("/Projects/2025"), "/Archive");
    expect(selectFor("/Projects/2025").value).toBe("/Archive");

    // User also merges /Gesendete Objekte into /Archive and sees the merged badge.
    await chooseSelect(selectFor("/Gesendete Objekte"), "/Archive");
    expect(container.textContent).toContain("Merged");

    // Start migration and verify payload contains updated selection and mapping.
    const startBtn = Array.from(container.querySelectorAll("button"))
      .find((b) => b.textContent?.trim() === "Start transfer") as HTMLButtonElement;
    await act(async () => {
      startBtn.click();
      await flush();
    });

    expect(onStartSuccess).toHaveBeenCalledWith("mig-mail-209", false);
    expect(startPayload).toMatchObject({
      mails: ["/INBOX", "/Gesendete Objekte", "/Projects/2025", "/Papierkorb"],
      conflict_strategy: "SKIP",
      mail_folder_mapping: {
        "/INBOX": "/INBOX",
        "/Gesendete Objekte": "/Archive",
        "/Projects/2025": "/Archive",
        "/Werbung": "/Junk",
        "/Papierkorb": "/Trash",
      },
    });
  });
});

describe("FileBrowser provider daily limit estimate", () => {
  let container: HTMLDivElement;
  let root: Root;

  beforeEach(async () => {
    await i18n.changeLanguage("en");
    vi.stubGlobal("fetch", apiFetch);
    configureApiClient({
      apiUrl: "https://api.example.test",
      getAccessToken: () => "token",
      setAccessToken: vi.fn(),
      onAuthFailure: vi.fn(),
    });
    vi.mocked(apiFetch).mockReset();
    vi.mocked(apiFetch).mockResolvedValue(jsonResponse({ success: true, items: [] }));
  });

  afterEach(() => {
    act(() => root?.unmount());
    container?.remove();
    vi.unstubAllGlobals();
  });

  it("shows a daily limit notice and duration estimate when migrating into Gmail", async () => {
    const gmailTargetCreds: MigrationConfig = {
      ...credentials,
      source_provider: "imap",
      source_url: "imaps://mail.example.test:993",
      target_provider: "gmail",
      target_url: "oauth://gmail",
    };
    const mailFolders: CloudFile[] = [{
      path: "/INBOX",
      name: "INBOX",
      size: 0,
      is_dir: true,
      hash: "",
      last_modified: "2026-01-01T00:00:00Z",
    }];

    vi.mocked(apiFetch).mockImplementation(async (url) => {
      const path = String(url);
      if (path.endsWith("/mail-folders/sizes")) {
        // 2,000 MB -> 4 days at 500 MB/day
        return jsonResponse({ success: true, folders: [
          { path: "/INBOX", role: "inbox", size_bytes: 2_000_000_000 },
          { path: "/Trash", role: "trash", size_bytes: 9_000_000_000 },
        ] });
      }
      if (path.endsWith("/mail-folders")) {
        return jsonResponse({
          success: true,
          source_folders: [{ path: "/INBOX", name: "INBOX", mailbox: "INBOX" }, { path: "/Trash", name: "Trash", mailbox: "Trash" }],
          target_folders: [],
          default_mapping: { "/INBOX": "/INBOX" },
          default_selected: ["/INBOX"],
        });
      }
      return jsonResponse({ success: true, items: [] });
    });

    container = document.createElement("div");
    document.body.append(container);
    root = createRoot(container);
    await act(async () => {
      root.render(
        <FileBrowser
          initialFiles={mailFolders}
          credentials={gmailTargetCreds}
          onBack={vi.fn()}
          onStartSuccess={vi.fn()}
        />,
      );
      await flush();
      await flush();
    });

    expect(container.textContent).toContain("500 MB");
    expect(container.textContent).toContain("~4 day(s)");
  });

  it("does not show a daily limit notice when neither provider has a known limit", async () => {
    const imapCreds: MigrationConfig = {
      ...credentials,
      source_provider: "imap",
      source_url: "imaps://src.example.test:993",
      target_provider: "imap",
      target_url: "imaps://tgt.example.test:993",
    };

    container = document.createElement("div");
    document.body.append(container);
    root = createRoot(container);
    await act(async () => {
      root.render(
        <FileBrowser
          initialFiles={initialFiles}
          credentials={imapCreds}
          onBack={vi.fn()}
          onStartSuccess={vi.fn()}
        />,
      );
      await flush();
    });

    expect(container.textContent).not.toContain("500 MB");
    expect(container.textContent).not.toContain("2,500 MB");
  });

  it("shows read-state notice, SKIP-only conflict mode, target folder picker, and deselects spam/trash for mail export", async () => {
    const exportCreds: MigrationConfig = {
      ...credentials,
      source_provider: "imap",
      source_url: "imaps://mail.example.test:993",
      target_provider: "nextcloud",
      target_url: "https://nc.example.test",
    };
    const mailFolders: CloudFile[] = [
      { path: "/INBOX", name: "INBOX", size: 0, is_dir: true, hash: "", last_modified: "2026-01-01T00:00:00Z", metadata: { custom_props: { imap_role: "inbox" } } },
      { path: "/Work", name: "Work", size: 0, is_dir: true, hash: "", last_modified: "2026-01-01T00:00:00Z" },
      { path: "/Spam", name: "Spam", size: 0, is_dir: true, hash: "", last_modified: "2026-01-01T00:00:00Z", metadata: { custom_props: { imap_role: "junk" } } },
      { path: "/Trash", name: "Trash", size: 0, is_dir: true, hash: "", last_modified: "2026-01-01T00:00:00Z", metadata: { custom_props: { imap_role: "trash" } } },
    ];
    vi.mocked(apiFetch).mockResolvedValue(jsonResponse({ success: true, migration_id: "mig-exp-1" }));
    const onStartSuccess = vi.fn();

    container = document.createElement("div");
    document.body.append(container);
    root = createRoot(container);
    await act(async () => {
      root.render(
        <FileBrowser
          initialFiles={mailFolders}
          credentials={exportCreds}
          onBack={vi.fn()}
          onStartSuccess={onStartSuccess}
        />,
      );
      await flush();
    });

    // User is told before the start that message state such as "read" is not exported.
    expect(container.textContent).toMatch(/read/i);
    expect(container.textContent).toMatch(/\.eml/i);
    expect(container.textContent).toMatch(/backup/i);

    // Target directory picker is available for file storage export targets.
    expect(container.textContent).toContain("Select folder");

    // OVERWRITE and RENAME conflict strategies are not offered for mail exports.
    expect(container.textContent).not.toContain("Overwrite");
    expect(container.textContent).not.toContain("Rename");

    // Starting the export submits selected non-spam/trash mail folders with SKIP.
    const startButton = Array.from(container.querySelectorAll("button"))
      .find((b) => b.textContent?.includes("Start transfer")) as HTMLButtonElement;
    await act(async () => {
      startButton.click();
      await flush();
    });

    const startCall = vi.mocked(apiFetch).mock.calls.find(([url]) => String(url).endsWith("/api/migration/start"));
    expect(startCall).toBeDefined();
    expect(JSON.parse(String(startCall?.[1]?.body))).toMatchObject({
      source_provider: "imap",
      target_provider: "nextcloud",
      conflict_strategy: "SKIP",
      paths: [],
      mails: ["/INBOX", "/Work"],
      target_dir: "/",
    });
    expect(onStartSuccess).toHaveBeenCalledWith("mig-exp-1", false);
  });

  it("allows switching to backup mode for a mail source and submits ['/'] when default selection is unchanged", async () => {
    await i18n.changeLanguage("en");
    const mailBackupCreds: MigrationConfig = {
      ...credentials,
      source_provider: "imap",
      source_url: "imaps://mail.example.test:993",
      source_profile_id: "p-mail",
      target_provider: "nextcloud",
      target_url: "https://nc.example.test",
      target_profile_id: "p-nc",
    };
    const mailFolders: CloudFile[] = [
      { path: "/INBOX", name: "INBOX", size: 0, is_dir: true, hash: "", last_modified: "2026-01-01T00:00:00Z", metadata: { custom_props: { imap_role: "inbox" } } },
      { path: "/Work", name: "Work", size: 0, is_dir: true, hash: "", last_modified: "2026-01-01T00:00:00Z" },
      { path: "/Spam", name: "Spam", size: 0, is_dir: true, hash: "", last_modified: "2026-01-01T00:00:00Z", metadata: { custom_props: { imap_role: "junk" } } },
      { path: "/Trash", name: "Trash", size: 0, is_dir: true, hash: "", last_modified: "2026-01-01T00:00:00Z", metadata: { custom_props: { imap_role: "trash" } } },
    ];
    const created: Array<Record<string, unknown>> = [];
    vi.mocked(apiFetch).mockImplementation((url, init) => {
      if (String(url).endsWith("/api/backup")) {
        created.push(JSON.parse(String(init?.body)) as Record<string, unknown>);
        return Promise.resolve(jsonResponse({ id: "backup-mail-1" }));
      }
      return Promise.resolve(jsonResponse({ success: true, items: [] }));
    });
    const onStartSuccess = vi.fn();

    container = document.createElement("div");
    document.body.append(container);
    root = createRoot(container);
    await act(async () => {
      root.render(
        <FileBrowser
          initialFiles={mailFolders}
          credentials={mailBackupCreds}
          onBack={vi.fn()}
          onStartSuccess={onStartSuccess}
        />,
      );
      await flush();
    });

    // Sync mode is not offered for mail endpoints, but Scheduled Backup is.
    const buttons = Array.from(container.querySelectorAll("button"));
    expect(buttons.find((b) => b.textContent?.includes("Synchronization"))).toBeUndefined();
    const backupTab = buttons.find((b) => b.textContent?.includes("Scheduled Backup")) as HTMLButtonElement;
    expect(backupTab).toBeDefined();

    await act(async () => {
      backupTab.click();
      await flush();
    });

    // BackupOptionsForm + BackupEncryptionFields with mail privacy notice are rendered.
    expect(container.textContent).toContain(i18n.t("backup.visibilityTargetMail"));
    expect(container.textContent).toContain(i18n.t("backup.visibilityOperatorMail"));
    const field = (label: string) =>
      Array.from(container.querySelectorAll<HTMLLabelElement>("label"))
        .find((el) => el.textContent?.trim() === label)?.control as HTMLInputElement | null;
    expect(field("Passphrase")).not.toBeNull();

    // Fill encryption fields and submit with default folder selection unchanged.
    const passphrase = "correct-horse-battery-staple";
    const enter = async (label: string, value: string) => {
      await act(async () => {
        const input = field(label)!;
        Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(input, value);
        input.dispatchEvent(new Event("input", { bubbles: true }));
      });
    };
    await enter("Passphrase", passphrase);
    await enter("Repeat passphrase", passphrase);
    const ack = field(i18n.t("backup.acknowledgeLoss"))!;
    await act(async () => { ack.click(); await flush(); });

    const createButton = Array.from(container.querySelectorAll("button"))
      .find((b) => b.textContent?.includes("Create backup")) as HTMLButtonElement;
    expect(createButton).toBeDefined();
    await act(async () => {
      createButton.click();
      await flush();
    });

    expect(created).toHaveLength(1);
    expect(created[0]).toMatchObject({
      source_profile_id: "p-mail",
      target_profile_id: "p-nc",
      selected_paths: ["/"],
    });
    expect(onStartSuccess).toHaveBeenCalledWith("backup-mail-1", false, true);
  });

  it("submits explicit folder paths for a mail backup when the user customizes selection", async () => {
    await i18n.changeLanguage("en");
    const mailBackupCreds: MigrationConfig = {
      ...credentials,
      source_provider: "imap",
      source_url: "imaps://mail.example.test:993",
      source_profile_id: "p-mail",
      target_provider: "nextcloud",
      target_url: "https://nc.example.test",
      target_profile_id: "p-nc",
    };
    const mailFolders: CloudFile[] = [
      { path: "/INBOX", name: "INBOX", size: 0, is_dir: true, hash: "", last_modified: "2026-01-01T00:00:00Z", metadata: { custom_props: { imap_role: "inbox" } } },
      { path: "/Work", name: "Work", size: 0, is_dir: true, hash: "", last_modified: "2026-01-01T00:00:00Z" },
      { path: "/Spam", name: "Spam", size: 0, is_dir: true, hash: "", last_modified: "2026-01-01T00:00:00Z", metadata: { custom_props: { imap_role: "junk" } } },
      { path: "/Trash", name: "Trash", size: 0, is_dir: true, hash: "", last_modified: "2026-01-01T00:00:00Z", metadata: { custom_props: { imap_role: "trash" } } },
    ];
    const created: Array<Record<string, unknown>> = [];
    vi.mocked(apiFetch).mockImplementation((url, init) => {
      if (String(url).endsWith("/api/backup")) {
        created.push(JSON.parse(String(init?.body)) as Record<string, unknown>);
        return Promise.resolve(jsonResponse({ id: "backup-mail-2" }));
      }
      return Promise.resolve(jsonResponse({ success: true, items: [] }));
    });

    container = document.createElement("div");
    document.body.append(container);
    root = createRoot(container);
    await act(async () => {
      root.render(
        <FileBrowser
          initialFiles={mailFolders}
          credentials={mailBackupCreds}
          onBack={vi.fn()}
          onStartSuccess={vi.fn()}
        />,
      );
      await flush();
    });

    // Switch to Scheduled Backup mode.
    const backupTab = Array.from(container.querySelectorAll("button"))
      .find((b) => b.textContent?.includes("Scheduled Backup")) as HTMLButtonElement;
    await act(async () => {
      backupTab.click();
      await flush();
    });

    // Uncheck /Work to customize selection.
    const selectWorkBtn = container.querySelector('button[aria-label="Select Work"]') as HTMLButtonElement | null;
    expect(selectWorkBtn).toBeTruthy();
    await act(async () => {
      selectWorkBtn!.click();
      await flush();
    });

    // Fill encryption fields and submit.
    const field = (label: string) =>
      Array.from(container.querySelectorAll<HTMLLabelElement>("label"))
        .find((el) => el.textContent?.trim() === label)?.control as HTMLInputElement | null;
    const passphrase = "correct-horse-battery-staple";
    const enter = async (label: string, value: string) => {
      await act(async () => {
        const input = field(label)!;
        Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(input, value);
        input.dispatchEvent(new Event("input", { bubbles: true }));
      });
    };
    await enter("Passphrase", passphrase);
    await enter("Repeat passphrase", passphrase);
    const ack = field(i18n.t("backup.acknowledgeLoss"))!;
    await act(async () => { ack.click(); await flush(); });

    const createButton = Array.from(container.querySelectorAll("button"))
      .find((b) => b.textContent?.includes("Create backup")) as HTMLButtonElement;
    await act(async () => {
      createButton.click();
      await flush();
    });

    expect(created).toHaveLength(1);
    expect(created[0]).toMatchObject({
      selected_paths: ["/INBOX"],
    });
  });
});
