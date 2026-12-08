<script setup lang="ts">
import { useI18n } from 'vue-i18n'
import { NButton, NCard } from 'naive-ui'
import { usePwa } from '../composables/usePwa'

const { t } = useI18n()
const { promptEvent, installed, secure, install } = usePwa()
</script>

<template>
  <NCard embedded size="small" :title="t('settings.pwa.title')" style="margin-top: 16px">
    <p v-if="installed" class="note">{{ t('settings.pwa.installed') }}</p>
    <p v-else-if="!secure" class="note">{{ t('settings.pwa.needHttps') }}</p>
    <template v-else-if="promptEvent">
      <p class="note">{{ t('settings.pwa.ready') }}</p>
      <NButton type="primary" @click="install">{{ t('settings.pwa.install') }}</NButton>
    </template>
    <p v-else class="note">{{ t('settings.pwa.manual') }}</p>
  </NCard>
</template>

<style scoped>
.note {
  margin: 0 0 var(--space-3);
  color: var(--text-muted);
  font-size: 0.86rem;
}
.note:last-child {
  margin-bottom: 0;
}
</style>
