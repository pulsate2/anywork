<script setup lang="ts">
import { computed } from 'vue'
import type { ResourceLimit } from '@/api/client'

const props = defineProps<{ percent: number; limit?: ResourceLimit }>()
const limitedPct = computed(() => props.limit?.state === 'limited' ? props.limit.usedPct : undefined)
const clamp = (value: number) => Math.max(0, Math.min(100, value))
</script>

<template>
  <div class="resource-bar" :title="`系统使用率 ${clamp(percent)}%${limitedPct !== undefined ? `；限制已使用 ${limitedPct}%` : ''}`">
    <div class="resource-fill" :style="{ width: clamp(percent) + '%' }" />
    <div v-if="limitedPct !== undefined" class="resource-limit-fill" :style="{ width: clamp(limitedPct) + '%' }" />
  </div>
</template>

<style scoped>
.resource-bar { position: relative; height: 8px; background: #eef0f4; border-radius: 4px; overflow: hidden; margin-bottom: 8px; }
.resource-fill { height: 100%; background: var(--lr-primary, #2563eb); border-radius: 4px; }
.resource-limit-fill { position: absolute; left: 0; bottom: 0; height: 4px; background: #d97706; border-radius: 4px; }
</style>
