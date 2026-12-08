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
