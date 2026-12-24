<template>
  <div>
    <div
      v-if="loading && items.length === 0"
      class="grid gap-5 grid-cols-1 md:grid-cols-2 xl:grid-cols-3 2xl:grid-cols-4"
    >
      <div
        v-for="i in 6"
        :key="i"
        class="p-5 rounded-2xl min-h-[280px] bg-white/70 dark:bg-dark-800/60 border border-gray-200/80 dark:border-dark-700/70 animate-pulse"
      >
        <div class="flex items-start gap-3">
          <div class="w-9 h-9 rounded-xl bg-gray-200 dark:bg-dark-700"></div>
          <div class="flex-1 space-y-2">
            <div class="h-4 w-2/3 rounded bg-gray-200 dark:bg-dark-700"></div>
            <div class="h-3 w-1/2 rounded bg-gray-200 dark:bg-dark-700"></div>
          </div>
          <div class="h-6 w-16 rounded-full bg-gray-200 dark:bg-dark-700"></div>
        </div>
        <div class="mt-5 grid grid-cols-2 gap-2">
          <div class="h-16 rounded-xl bg-gray-100 dark:bg-dark-900/40"></div>
          <div class="h-16 rounded-xl bg-gray-100 dark:bg-dark-900/40"></div>
        </div>
        <div class="mt-6 h-5 w-full rounded bg-gray-100 dark:bg-dark-900/40"></div>
      </div>
    </div>

    <EmptyState
      v-else-if="items.length === 0"
      :title="t('channelStatus.empty.title')"
      :description="t('channelStatus.empty.description')"
    />

    <div v-else class="monitor-groups grid gap-x-5 gap-y-8 [--columns:1] md:[--columns:2] xl:[--columns:3] 2xl:[--columns:4]">
      <section
        v-for="group in groups"
        :key="group.id"
        :aria-label="group.name"
        class="min-w-0 space-y-4"
        :style="{ '--card-count': group.items.length }"
      >
        <header>
          <h2 class="min-w-0 break-words [overflow-wrap:anywhere] text-lg font-semibold text-gray-900 dark:text-gray-100">
            {{ group.name }}
          </h2>
        </header>
        <div class="monitor-group-cards grid gap-5">
          <MonitorCard
            v-for="item in group.items"
            :key="item.id"
            :item="item"
            :window="window"
            :availability-value="resolveAvailability(item)"
            :countdown-seconds="countdownSeconds"
            @click="emit('cardClick', item)"
          />
        </div>
      </section>
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import type { UserMonitorView, UserMonitorDetail } from '@/api/channelMonitor'
import EmptyState from '@/components/common/EmptyState.vue'
import MonitorCard from './MonitorCard.vue'

const props = defineProps<{
  items: UserMonitorView[]
  window: '7d' | '15d' | '30d'
  countdownSeconds?: number | null
  loading: boolean
  detailCache: Record<number, UserMonitorDetail>
}>()

const emit = defineEmits<{
  (e: 'cardClick', item: UserMonitorView): void
}>()

const { t } = useI18n()

const groups = computed(() => {
  const byId = new Map<number, { id: number; name: string; sortOrder: number; items: UserMonitorView[] }>()
  for (const item of props.items) {
    const group = byId.get(item.display_group_id)
    if (group) group.items.push(item)
    else byId.set(item.display_group_id, {
      id: item.display_group_id,
      name: item.display_group_name,
      sortOrder: item.display_group_sort_order,
      items: [item],
    })
  }

  const result = Array.from(byId.values())
  result.sort((a, b) => a.sortOrder - b.sortOrder || a.id - b.id)
  for (const group of result) {
    group.items.sort((a, b) => a.sort_order - b.sort_order || a.id - b.id)
  }
  return result
})

function resolveAvailability(item: UserMonitorView): number | null {
  if (props.window === '7d') {
    return item.availability_7d ?? null
  }
  const detail = props.detailCache[item.id]
  if (!detail) return null
  const primary = detail.models.find(m => m.model === item.primary_model)
  if (!primary) return null
  return props.window === '15d' ? primary.availability_15d ?? null : primary.availability_30d ?? null
}
</script>

<style scoped>
.monitor-groups {
  grid-template-columns: repeat(var(--columns), minmax(0, 1fr));
}

.monitor-groups > section {
  --group-columns: min(var(--card-count), var(--columns));
  grid-column: span var(--group-columns);
}

.monitor-group-cards {
  grid-template-columns: repeat(var(--group-columns), minmax(0, 1fr));
}
</style>
