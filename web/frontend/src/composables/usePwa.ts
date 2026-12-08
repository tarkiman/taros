import { ref } from 'vue'

// Chrome's install prompt event, not part of the standard DOM typings.
interface InstallPromptEvent extends Event {
  prompt(): Promise<void>
  userChoice: Promise<{ outcome: 'accepted' | 'dismissed' }>
}

// Module-level: the browser fires beforeinstallprompt once, early, usually
// long before the Settings page that offers the button is mounted.
const promptEvent = ref<InstallPromptEvent | null>(null)
const installed = ref(window.matchMedia('(display-mode: standalone)').matches)

window.addEventListener('beforeinstallprompt', (e) => {
  e.preventDefault()
  promptEvent.value = e as InstallPromptEvent
})
window.addEventListener('appinstalled', () => {
  installed.value = true
  promptEvent.value = null
})

// Browsers only expose service workers to secure contexts (HTTPS or
// localhost); over plain HTTP on a LAN address this is a no-op.
if (import.meta.env.PROD && window.isSecureContext && 'serviceWorker' in navigator) {
  window.addEventListener('load', () => {
    navigator.serviceWorker.register('/sw.js').catch((err) => console.warn('service worker:', err))
  })
}

export function usePwa() {
  async function install() {
    const e = promptEvent.value
    if (!e) return
    promptEvent.value = null // the event can only be used once
    await e.prompt()
  }
  return { promptEvent, installed, secure: window.isSecureContext, install }
}
