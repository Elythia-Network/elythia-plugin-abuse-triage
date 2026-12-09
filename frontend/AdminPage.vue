<!--
SPDX-FileCopyrightText: Elythia-Network
SPDX-License-Identifier: AGPL-3.0-only
-->

<template>
<div class="_gaps_m" :class="$style.root">
	<div v-if="loadError" :class="$style.error">{{ loadError }}</div>
	<MkLoading v-else-if="!state || !draft"/>

	<template v-else>
		<div v-if="!state.canEdit" :class="$style.note">設定を変えられるのは管理者だけです。ここでは見るだけです。</div>
		<div :class="$style.note">
			通報が届くと、通報の本文・指された投稿・対象のアカウントの概要をAnthropic社のClaude APIへ送り、一次整理を通報のカードに出します。
			出力は提案として表示するだけで、凍結・削除・解決などの操作はしません。
		</div>

		<MkFolder :defaultOpen="true">
			<template #label>APIキー</template>
			<MkPluginSecrets plugin="abuse-triage"/>
		</MkFolder>

		<MkFolder :defaultOpen="true">
			<template #label>設定</template>
			<div class="_gaps_s">
				<MkSwitch v-model="draft.enabled" :disabled="!state.canEdit">通報を一次整理する</MkSwitch>
				<MkSelect v-model="draft.model" :items="modelItems" :disabled="!state.canEdit">
					<template #label>モデル</template>
					<template #caption>{{ modelCaption }}</template>
				</MkSelect>
				<MkInput v-model="draft.moderatorId" type="text" :disabled="!state.canEdit">
					<template #label>通報を読むモデレーターのID</template>
					<template #caption>通報の本文と投稿を、このアカウントの権限で読みます。モデレーターか管理者のIDを入れてください (ユーザーのモデレーション画面に出るID)。</template>
				</MkInput>
				<div v-if="state.moderator" :class="state.moderator.valid ? $style.ok : $style.error">
					<template v-if="state.moderator.valid">@{{ state.moderator.username }} として読みます。</template>
					<template v-else>このアカウントでは通報を読めません (権限が無い・凍結・削除のいずれか)。</template>
				</div>
				<MkInput v-model="draft.dailyLimit" type="number" :min="0" :disabled="!state.canEdit">
					<template #label>1日の上限 (回)</template>
					<template #caption>過去24時間にClaude APIを呼んだ回数で数えます。上限に達した通報は「未整理」のままになります。0にすると呼びません。</template>
				</MkInput>
				<MkSwitch v-model="draft.sendFollowers" :disabled="!state.canEdit">フォロワー限定の投稿も送る</MkSwitch>
				<MkSwitch v-model="draft.sendSpecified" :disabled="!state.canEdit">指名 (ダイレクト) の投稿も送る</MkSwitch>
				<div v-if="draft.sendSpecified" :class="$style.warn">当事者だけに宛てた投稿の本文も外部へ送ります。プライバシーポリシーへの記載を確かめてください。</div>
				<div class="_buttons">
					<MkButton primary :disabled="busy || !state.canEdit" @click="save">保存</MkButton>
				</div>
				<div v-if="saveError" :class="$style.error">{{ saveError }}</div>
				<div v-else-if="saved" :class="$style.ok">保存しました</div>
			</div>
		</MkFolder>

		<MkFolder :defaultOpen="true">
			<template #label>使った量</template>
			<div class="_gaps_s">
				<div>過去24時間: {{ state.usage.calls24h }} 回 / 上限 {{ state.settings.dailyLimit }} 回</div>
				<div>過去30日: {{ state.usage.calls30d }} 回、概算 {{ usd(state.usage.costUsd30d) }}</div>
				<div :class="$style.note">
					整理済み {{ state.usage.outcomes.done ?? 0 }} 件 ・ 失敗 {{ state.usage.outcomes.failed ?? 0 }} 件 ・
					整理しなかった {{ state.usage.outcomes.skipped ?? 0 }} 件 ・ 再試行待ち {{ state.usage.outcomes.retry ?? 0 }} 件
				</div>
				<div :class="$style.note">概算は公式の定価から計算した目安で、請求額を保証するものではありません。</div>
			</div>
		</MkFolder>
	</template>
</div>
</template>

<script lang="ts" setup>
import { ref, computed, onMounted } from 'vue';
import { MkInput, MkButton, MkFolder, MkLoading, MkSelect, MkSwitch, MkPluginSecrets } from '@/plugin-api.js';
import { api, errorMessage, usd } from './api.js';
import type { Settings, State } from './api.js';

const state = ref<State | null>(null);
const draft = ref<Settings | null>(null);
const loadError = ref('');
const saveError = ref('');
const saved = ref(false);
const busy = ref(false);

const modelItems = computed(() => (state.value?.models ?? []).map(m => ({ label: m.label, value: m.id })));

// 1件あたりの費用の目安。材料が入力で約3,000 token、出力 (思考を含む) が
// 約1,500 tokenとして見積もる。
const modelCaption = computed(() => {
	const m = state.value?.models.find(x => x.id === draft.value?.model);
	if (!m) return '';
	const perReport = (3000 * m.price.input + 1500 * m.price.output) / 1e6;
	return `1件あたりの目安は ${usd(perReport)} です (入力 ${m.price.input} / 出力 ${m.price.output} USD・100万tokenあたり)。`;
});

function apply(s: State) {
	state.value = s;
	draft.value = { ...s.settings };
}

async function load() {
	try {
		apply(await api<State>('admin/state'));
	} catch (err) {
		loadError.value = errorMessage(err);
	}
}

async function save() {
	const d = draft.value;
	if (!d) return;
	busy.value = true;
	saveError.value = '';
	saved.value = false;
	try {
		// MkInputのnumberは空欄でnullやNaNになることがある。サーバーは今の設定の
		// 上に重ねるので、nullだと前の値が黙って残る。有限でない値は0に寄せる。
		const n = Number(d.dailyLimit);
		apply(await api<State>('admin/settings', { settings: { ...d, dailyLimit: Number.isFinite(n) ? n : 0 } }));
		saved.value = true;
	} catch (err) {
		saveError.value = errorMessage(err);
	} finally {
		busy.value = false;
	}
}

onMounted(load);
</script>

<style lang="scss" module>
.root {
	padding: 16px;
}

.note {
	font-size: 0.85em;
	opacity: 0.8;
}

.error {
	color: var(--MI_THEME-error);
	overflow-wrap: anywhere;
}

.warn {
	color: var(--MI_THEME-warn);
	overflow-wrap: anywhere;
}

.ok {
	color: var(--MI_THEME-success);
}
</style>
