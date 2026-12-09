<!--
SPDX-FileCopyrightText: Elythia-Network
SPDX-License-Identifier: AGPL-3.0-only
-->

<template>
<!--
	権限が無いときと読み込みに失敗したときは何も出さない。通報のカードには
	本体の情報があるので、空の枠が挟まる方が邪魔になる。
-->
<div v-if="row" :class="$style.root">
	<div :class="$style.head">
		<i class="ti ti-sparkles"></i>
		<span>AIによる一次整理</span>
		<span :class="$style.meta">モデルの出力です。操作は行いません。判断はモデレーターが行ってください。</span>
	</div>

	<template v-if="row.status === 'done' && row.result">
		<div :class="$style.badges">
			<span :class="[$style.badge, $style['sev_' + row.result.severity]]">深刻度: {{ severityLabel(row.result.severity) }}</span>
			<span :class="$style.badge">提案: {{ actionLabel(row.result.suggestedAction) }}</span>
		</div>
		<div :class="$style.text">{{ row.result.summary }}</div>
		<div v-if="row.result.matchedRules.length > 0">
			<div :class="$style.label">該当しそうなルール</div>
			<ul :class="$style.list">
				<li v-for="r in row.result.matchedRules" :key="r.rule">
					<b>{{ r.rule }}. {{ r.text }}</b> — {{ r.reason }}
				</li>
			</ul>
		</div>
		<div v-if="row.result.evidence.length > 0">
			<div :class="$style.label">根拠にした投稿</div>
			<ul :class="$style.list">
				<li v-for="e in row.result.evidence" :key="e.noteId">
					<MkA :to="`/notes/${e.noteId}`" class="_link">{{ e.noteId }}</MkA> — {{ e.reason }}
				</li>
			</ul>
		</div>
		<details v-if="row.result.rationale">
			<summary :class="$style.label">理由</summary>
			<div :class="$style.text">{{ row.result.rationale }}</div>
		</details>
		<div :class="$style.meta">{{ row.model }}<template v-if="row.finishedAt"> ・ <MkTime :time="row.finishedAt"/></template></div>
	</template>

	<div v-else :class="$style.meta">
		<template v-if="row.status === 'none' || row.status === 'running'">未整理</template>
		<template v-else>未整理: {{ reasonLabel(row.reason) }}</template>
	</div>
</div>
</template>

<script lang="ts" setup>
import { ref, onMounted } from 'vue';
import { MkA, MkTime } from '@/plugin-api.js';
import type { SlotContext } from '@/plugin-api.js';
import { api, actionLabel, reasonLabel, severityLabel } from './api.js';
import type { Row } from './api.js';

const props = defineProps<{ ctx: SlotContext }>();

const row = ref<Row | null>(null);

// 描画のたびに読み直す (カードを開き直すと描き直されることがある)。
onMounted(async () => {
	const report = props.ctx.report;
	if (report == null) return;
	try {
		row.value = await api<Row>('triage', { reportId: report.id });
	} catch {
		row.value = null;
	}
});
</script>

<style lang="scss" module>
.root {
	display: flex;
	flex-direction: column;
	gap: 8px;
	padding: 10px 12px;
	border: solid 1px var(--MI_THEME-divider);
	border-radius: 8px;
	font-size: 0.9em;
}

.head {
	display: flex;
	align-items: baseline;
	flex-wrap: wrap;
	gap: 4px 8px;
	font-weight: 700;
}

.badges {
	display: flex;
	flex-wrap: wrap;
	gap: 6px;
}

.badge {
	padding: 2px 8px;
	border-radius: 999px;
	background: var(--MI_THEME-buttonBg);
}

.sev_high,
.sev_critical {
	color: var(--MI_THEME-error);
}

.sev_medium {
	color: var(--MI_THEME-warn);
}

.label {
	opacity: 0.7;
	font-size: 0.9em;
}

.text {
	white-space: pre-wrap;
	overflow-wrap: anywhere;
}

.list {
	margin: 4px 0 0 0;
	padding-left: 1.2em;
	overflow-wrap: anywhere;
}

.meta {
	opacity: 0.6;
	font-size: 0.85em;
	font-weight: normal;
}
</style>
