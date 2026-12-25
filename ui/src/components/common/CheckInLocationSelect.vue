<script setup lang="ts">
import { ref, onMounted } from 'vue'
import { pb } from '@/utils/pb'
import { useToast } from '@/composables/useToast'
import { recall, remember } from '@/utils/remembered'
import type { Location } from '@/types/pocketbase'

/**
 * Which site a visitor is being checked in at. Starts on the one this browser used last,
 * and is plain text on an install with a single location, where there is nothing to choose.
 *
 * The site is asked for rather than worked out from the pass: a preset can cover several
 * sites, and somebody can turn up at a different one. A wrong building on a list used in
 * an evacuation is worse than a question at the desk.
 */
const model = defineModel<string>({ required: true })
/**
 * They are already on site, so this offers to move them. It starts blank, because the
 * desk's usual site is most likely where they already are, and it is not drawn when there
 * is nowhere else to go.
 */
const props = defineProps<{ moving?: boolean }>()

const STORAGE_KEY = 'sa.checkin.location'
const toast = useToast()
const locations = ref<Location[]>([])

async function load() {
  try {
    locations.value = await pb.collection('locations').getFullList<Location>({ sort: 'name,code' })
  } catch (err: any) {
    toast.error(err?.message || 'Failed to load locations')
    return
  }
  if (props.moving) {
    model.value = ''
    return
  }
  const last = recall(STORAGE_KEY)
  if (locations.value.length === 1) model.value = locations.value[0].id
  // Only a site that still exists: a remembered id can outlive its location.
  else model.value = locations.value.some((l) => l.id === last) ? last : ''
}

function choose(e: Event) {
  // Not read back from `model`, which still holds the old value until the parent renders.
  const id = (e.target as HTMLSelectElement).value
  model.value = id
  if (!props.moving) remember(STORAGE_KEY, id)
}

onMounted(load)
</script>

<template>
  <select
    v-if="locations.length !== 1"
    :value="model"
    class="select select-bordered select-sm w-full sm:w-56"
    aria-label="Check-in location"
    @change="choose"
  >
    <option value="" disabled>{{ moving ? 'Move to…' : 'Choose a location…' }}</option>
    <option v-for="l in locations" :key="l.id" :value="l.id">{{ l.name || l.code }}</option>
  </select>
  <!-- Said rather than hidden, so a form that labels this field never shows a bare label. -->
  <span v-else-if="!moving" class="text-sm self-center">{{ locations[0].name || locations[0].code }}</span>
</template>
