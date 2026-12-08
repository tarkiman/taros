<script setup lang="ts">
// Who may reach this site (internal/gateway/forward.go + protect.go): the protected
// RTSP relay, and TCP forwards to other devices. Every change re-asks the dashboard
// password.
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import { NAlert, NButton, NCard, NInput, NInputNumber, NModal, NSpace, NTag, useMessage } from 'naive-ui'
import { ApiError } from '../../api/client'
import { accessApi, type AccessStatus, type ForwardStatus } from '../../api/gateway'
import { currentPassword } from '../../utils/inputProps'

const emit = defineEmits<{ changed: [] }>()
const { t } = useI18n()
const message = useMessage()

const data = ref<AccessStatus | null>(null)
const loadError = ref('')
let timer: number | undefined

async function load() {
  try {
    data.value = await accessApi.status()
    loadError.value = ''
  } catch (e) {
    loadError.value = e instanceof Error ? e.message : String(e)
  }
}
onMounted(() => {
  load()
  timer = window.setInterval(() => !document.hidden && load(), 10_000)
})
onBeforeUnmount(() => clearInterval(timer))

const rtsp = computed(() => data.value?.forwards.find((f) => f.name === 'rtsp'))
const others = computed(() => data.value?.forwards.filter((f) => f.name !== 'rtsp') ?? [])

// One dialog for every change.
type Action = 'protect' | 'allow' | 'unprotect' | 'add' | 'edit' | 'delete'
const action = ref<Action | null>(null)
const form = ref({ name: '', port: null as number | null, target: '', allow: '', password: '' })
const busy = ref(false)
const error = ref('')

const needsAllow = computed(() => action.value !== 'unprotect' && action.value !== 'delete')
const needsForward = computed(() => action.value === 'add' || action.value === 'edit')
const allowList = computed(() => form.value.allow.split(/[\s,]+/).filter(Boolean))
const ready = computed(
  () =>
    !!form.value.password &&
    (!needsAllow.value || allowList.value.length > 0) &&
    (!needsForward.value || (!!form.value.name && !!form.value.port && !!form.value.target)),
)

function open(a: Action, fw?: ForwardStatus) {
  const suggested = data.value?.suggestedAllow ?? []
  form.value = {
    name: fw?.name ?? '',
    port: fw?.port ?? null,
    target: fw?.target ?? '',
    allow: (fw?.allow ?? suggested).join(', '),
    password: '',
  }
  error.value = ''
  action.value = a
}

async function submit() {
  if (!ready.value || busy.value) return
  busy.value = true
  error.value = ''
  const { name, port, target, password } = form.value
  try {
    if (action.value === 'protect' || action.value === 'allow') await accessApi.protect(allowList.value, password)
    else if (action.value === 'unprotect') await accessApi.unprotect(password)
    else if (action.value === 'delete') await accessApi.removeForward(name, password)
    else if (action.value === 'add' && data.value?.forwards.some((f) => f.name === name)) {
      error.value = t('gateway.access.nameTaken')
      return
    } else await accessApi.putForward(name, { port: port!, target, allow: allowList.value }, password)
    action.value = null
    message.success(t('gateway.access.saved'))
    await load()
    emit('changed')
  } catch (e) {
    error.value = e instanceof ApiError && e.status === 403 ? t('common.wrongPassword') : e instanceof Error ? e.message : String(e)
    load()
  } finally {
    busy.value = false
    form.value.password = ''
  }
}
</script>

<template>
  <NCard size="small" :title="t('gateway.access.title')">
    <NAlert v-if="loadError" type="warning" :show-icon="false">{{ loadError }}</NAlert>
    <NSpace v-else-if="data" vertical :size="14">
      <section>
        <div class="row">
          <b>{{ t('gateway.access.relay') }}</b>
          <NTag size="small" :bordered="false" :type="data.protected ? 'success' : 'warning'">
            {{ data.protected ? t('gateway.access.protected') : t('gateway.access.open') }}
          </NTag>
        </div>
        <p class="muted small">{{ data.protected ? t('gateway.access.protectedHint') : t('gateway.access.openHint') }}</p>
        <NAlert v-if="data.go2rtcError" type="warning" :show-icon="false">{{ data.go2rtcError }}</NAlert>
        <NAlert v-else-if="data.blocker" type="info" :show-icon="false">{{ t(`gateway.access.blocker.${data.blocker}`) }}</NAlert>
        <template v-if="rtsp">
          <div class="row small">
            <code class="mono">{{ rtsp.listening.join(', ') || '—' }} → {{ rtsp.target }}</code>
            <span>{{ t('gateway.access.allowed') }}: {{ rtsp.allow.join(', ') }}</span>
          </div>
          <div class="muted small">
            {{ t('gateway.access.clients') }}: {{ rtsp.clients.join(', ') || '—' }}
            <template v-if="rtsp.denied"> · {{ t('gateway.access.denied', { n: rtsp.denied, ip: rtsp.lastDenied }) }}</template>
          </div>
          <NAlert v-if="rtsp.error" type="error" :show-icon="false">
            {{ rtsp.error === 'no_zerotier' ? t('gateway.access.blocker.no_zerotier') : rtsp.error }}
          </NAlert>
        </template>
        <NSpace class="actions" :size="6">
          <template v-if="rtsp">
            <NButton size="small" @click="open('allow', rtsp)">{{ t('gateway.access.editAllow') }}</NButton>
            <NButton size="small" @click="open('unprotect')">{{ t('gateway.access.unprotect') }}</NButton>
          </template>
          <NButton v-if="!data.protected" size="small" type="primary" :disabled="!!data.blocker || !!data.go2rtcError" @click="open('protect')">
            {{ t('gateway.access.protect') }}
          </NButton>
        </NSpace>
      </section>

      <section>
        <div class="row">
          <b>{{ t('gateway.access.forwards') }}</b>
          <NButton size="tiny" @click="open('add')">{{ t('gateway.access.add') }}</NButton>
        </div>
        <p class="muted small">{{ t('gateway.access.forwardsHint') }}</p>
        <p v-if="!others.length" class="muted small">{{ t('gateway.access.none') }}</p>
        <div v-for="f in others" :key="f.name" class="forward">
          <div class="row">
            <b>{{ f.name }}</b>
            <NTag size="small" :bordered="false" :type="f.error ? 'error' : 'success'">
              {{ f.error ? t('gateway.access.notListening') : t('gateway.access.listening') }}
            </NTag>
            <code class="mono">{{ data.zerotierIp || 'zerotier' }}:{{ f.port }} → {{ f.target }}</code>
          </div>
          <div class="muted small">
            {{ t('gateway.access.allowed') }}: {{ f.allow.join(', ') }} · {{ t('gateway.access.clients') }}: {{ f.clients.length }}
            <template v-if="f.denied"> · {{ t('gateway.access.denied', { n: f.denied, ip: f.lastDenied }) }}</template>
            <template v-if="f.error && f.error !== 'no_zerotier'"> · {{ f.error }}</template>
          </div>
          <NSpace :size="6">
            <NButton size="tiny" @click="open('edit', f)">{{ t('gateway.relay.edit') }}</NButton>
            <NButton size="tiny" quaternary type="error" @click="open('delete', f)">{{ t('gateway.relay.delete') }}</NButton>
          </NSpace>
        </div>
      </section>
    </NSpace>

    <NModal
      :show="!!action"
      preset="card"
      :title="action ? t(`gateway.access.dialog.${action}.title`) : ''"
      style="width: min(460px, 94vw)"
      :mask-closable="!busy"
      :closable="!busy"
      @update:show="(v: boolean) => !v && !busy && (action = null)"
    >
      <NSpace v-if="action" vertical :size="12">
        <span class="small">{{ t(`gateway.access.dialog.${action}.body`, { name: form.name }) }}</span>
        <template v-if="needsForward">
          <label>
            {{ t('gateway.access.name') }}
            <NInput v-model:value="form.name" :disabled="action === 'edit'" placeholder="router" />
          </label>
          <label>
            {{ t('gateway.access.port') }}
            <NInputNumber v-model:value="form.port" :min="1" :max="65535" :show-button="false" placeholder="18080" style="width: 100%" />
          </label>
          <label>
            {{ t('gateway.access.target') }}
            <NInput v-model:value="form.target" placeholder="192.168.1.1:80" />
          </label>
        </template>
        <label v-if="needsAllow">
          {{ t('gateway.access.allowLabel') }}
          <NInput v-model:value="form.allow" placeholder="172.22.244.135" />
        </label>
        <NInput
          v-model:value="form.password"
          type="password"
          show-password-on="click"
          :placeholder="t('common.dashboardPassword')"
          :input-props="currentPassword('gateway-access-password')"
          :disabled="busy"
          @keyup.enter="submit"
        />
        <NAlert v-if="error" type="error" :show-icon="false">{{ error }}</NAlert>
        <NSpace justify="end">
          <NButton :disabled="busy" @click="action = null">{{ t('common.cancel') }}</NButton>
          <NButton :type="action === 'delete' || action === 'unprotect' ? 'warning' : 'primary'" :loading="busy" :disabled="!ready" @click="submit">
            {{ t(`gateway.access.dialog.${action}.ok`) }}
          </NButton>
        </NSpace>
      </NSpace>
    </NModal>
  </NCard>
</template>

<style scoped>
.row {
  display: flex;
  gap: 8px;
  align-items: center;
  flex-wrap: wrap;
}
p {
  margin: 6px 0;
}
.actions {
  margin-top: 8px;
}
.forward {
  display: flex;
  flex-direction: column;
  gap: 4px;
  padding: 8px 0;
  border-top: 1px solid var(--glass-border);
}
.mono {
  font-size: 12px;
  word-break: break-all;
}
.muted {
  opacity: 0.7;
}
.small {
  font-size: 12px;
}
</style>
