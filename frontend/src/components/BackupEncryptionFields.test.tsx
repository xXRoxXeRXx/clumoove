import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import i18n from "../i18n";
import { DEFAULT_BACKUP_ENCRYPTION } from "../utils/passphrase";
import { BackupEncryptionFields } from "./BackupEncryptionFields";

globalThis.IS_REACT_ACT_ENVIRONMENT = true;

describe("BackupEncryptionFields", () => {
  let container: HTMLDivElement;
  let root: Root;

  beforeEach(async () => {
    await i18n.changeLanguage("en");
    container = document.createElement("div");
    document.body.appendChild(container);
    root = createRoot(container);
  });

  afterEach(async () => {
    await act(async () => {
      root.unmount();
    });
    container.remove();
  });

  it.each(["en", "de"] as const)(
    "discloses that subject, sender and date stay readable for the operator in mail backups (%s)",
    async (language) => {
      await act(async () => {
        await i18n.changeLanguage(language);
        root.render(
          <BackupEncryptionFields
            value={DEFAULT_BACKUP_ENCRYPTION}
            onChange={vi.fn()}
            failedAttempts={0}
            isMailBackup
          />,
        );
      });

      const targetText = i18n.t("backup.visibilityTargetMail");
      const operatorText = i18n.t("backup.visibilityOperatorMail");
      expect(targetText).not.toContain("backup.");
      expect(operatorText).not.toContain("backup.");
      expect(container.textContent).toContain(targetText);
      expect(container.textContent).toContain(operatorText);
      expect(container.textContent).not.toContain(i18n.t("backup.visibilityOperator"));
    },
  );

  it("keeps file visibility notices when isMailBackup is false", async () => {
    await act(async () => {
      root.render(
        <BackupEncryptionFields
          value={DEFAULT_BACKUP_ENCRYPTION}
          onChange={vi.fn()}
          failedAttempts={0}
          isMailBackup={false}
        />,
      );
    });

    expect(container.textContent).toContain(i18n.t("backup.visibilityTarget"));
    expect(container.textContent).toContain(i18n.t("backup.visibilityOperator"));
    expect(container.textContent).not.toContain(i18n.t("backup.visibilityOperatorMail"));
  });

  it("hides the mail visibility notices when encryption is turned off", async () => {
    await act(async () => {
      root.render(
        <BackupEncryptionFields
          value={{ ...DEFAULT_BACKUP_ENCRYPTION, enabled: false }}
          onChange={vi.fn()}
          failedAttempts={0}
          isMailBackup
        />,
      );
    });

    expect(container.textContent).not.toContain(i18n.t("backup.visibilityOperatorMail"));
    expect(container.textContent).toContain(i18n.t("backup.unencryptedTitle"));
  });
});
