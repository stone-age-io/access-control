<script setup lang="ts">
/**
 * The firmware of an ESP32 board: upload the update file of a release, and tell
 * this board to install it. One file is kept, for all boards of the model.
 */
import { ref, computed, onMounted } from 'vue'
import { pb } from '@/utils/pb'
import { useAuthStore } from '@/stores/auth'
import { useToast } from '@/composables/useToast'
import { useConfirm } from '@/composables/useConfirm'
import { formatDate } from '@/utils/format'
import type { Controller } from '@/types/pocketbase'
import BaseCard from '@/components/ui/BaseCard.vue'
import DataField from '@/components/ui/DataField.vue'

interface Firmware {
  model: string
  version: string
  uploaded: string
}

const props = defineProps<{ controller: Controller }>()
const auth = useAuthStore()
const toast = useToast()
const { confirm } = useConfirm()

const canEdit = computed(() => auth.can('topology'))
const uploaded = ref<Firmware | null>(null)
const problem = ref('')
const uploading = ref(false)
const updating = ref(false)
const fileInput = ref<HTMLInputElement | null>(null)

const isCurrent = computed(() => !!uploaded.value && uploaded.value.version === props.controller.version)

async function load() {
  try {
    const res = await pb.send<{ firmware: Firmware[] }>('/api/firmware', { method: 'GET' })
    uploaded.value = res.firmware.find((f) => f.model === props.controller.model) ?? null
    problem.value = ''
  } catch (err: any) {
    problem.value = err?.message || 'Failed to load the firmware'
  }
}

async function upload(e: Event) {
  const input = e.target as HTMLInputElement
  const file = input.files?.[0]
  if (!file) return
  uploading.value = true
  problem.value = ''
  try {
    const body = new FormData()
    body.append('file', file)
    const res = await pb.send<{ version: string }>('/api/firmware', { method: 'POST', body })
    toast.success(`Uploaded ${res.version}`)
    await load()
  } catch (err: any) {
    problem.value = err?.message || 'Failed to upload the firmware'
  } finally {
    uploading.value = false
    input.value = '' // so that the same file can be chosen again
  }
}

async function update() {
  if (!uploaded.value) return
  const { code } = props.controller
  const { version } = uploaded.value
  const ok = await confirm({
    title: 'Update Controller',
    message: `Install ${version} on "${code}"?`,
    details:
      'Taps are slower for about 20 seconds. Then the board restarts, and its doors do not answer for a few seconds. If the new firmware cannot connect, the board goes back to the old one within about 10 minutes.',
    confirmText: 'Update',
    variant: 'warning',
  })
  if (!ok) return
  updating.value = true
  problem.value = ''
  try {
    await pb.send(`/api/controllers/${props.controller.id}/update`, { method: 'POST', body: {}, requestKey: null })
    toast.success(`${code} has installed ${version} and restarts. Its version changes here when it is back.`)
  } catch (err: any) {
    problem.value = err?.message || 'Failed to update the controller'
  } finally {
    updating.value = false
  }
}

onMounted(load)
</script>

<template>
  <BaseCard title="Firmware">
    <template v-if="canEdit" #actions>
      <input ref="fileInput" type="file" accept=".bin" class="hidden" aria-label="Firmware update file" @change="upload" />
      <button class="btn btn-sm btn-outline" :disabled="uploading || updating" @click="fileInput?.click()">
        <span v-if="uploading" class="loading loading-spinner loading-xs"></span>
        Upload file
      </button>
      <button v-if="uploaded && !isCurrent" class="btn btn-sm btn-primary" :disabled="uploading || updating" @click="update">
        <span v-if="updating" class="loading loading-spinner loading-xs"></span>
        {{ updating ? 'Updating…' : 'Update' }}
      </button>
    </template>
    <div class="field-grid">
      <DataField label="On this board">
        <span class="font-mono text-sm">{{ controller.version || 'unknown' }}</span>
      </DataField>
      <DataField label="Uploaded">
        <span v-if="uploaded" class="font-mono text-sm" :title="formatDate(uploaded.uploaded)">{{ uploaded.version }}</span>
        <span v-else class="opacity-40">none</span>
        <span v-if="isCurrent" class="text-sm opacity-60"> (up to date)</span>
      </DataField>
    </div>
    <div v-if="problem" role="alert" class="text-sm text-error">{{ problem }}</div>
    <div v-if="canEdit && !uploaded && !problem" class="text-sm opacity-60">
      Upload the update file of a release (kincony-f8-…-update.bin).
    </div>
  </BaseCard>
</template>
