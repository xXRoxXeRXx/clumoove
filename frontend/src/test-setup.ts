// Tests read translations synchronously, so wait for the active language catalog first.
import { i18nReady } from './i18n';

// jsdom does not implement native <dialog>.showModal() / .close() yet, which Astryx Dialog/AlertDialog use.
if (typeof HTMLDialogElement !== 'undefined') {
  if (!HTMLDialogElement.prototype.showModal) {
    HTMLDialogElement.prototype.showModal = function showModal() {
      this.setAttribute('open', '');
    };
  }
  if (!HTMLDialogElement.prototype.close) {
    HTMLDialogElement.prototype.close = function close() {
      this.removeAttribute('open');
      this.dispatchEvent(new Event('close'));
    };
  }
}

await i18nReady;
