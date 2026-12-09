/*
 * SPDX-FileCopyrightText: Elythia-Network
 * SPDX-License-Identifier: AGPL-3.0-only
 */

import { definePlugin } from '@/plugin-api.js';
import { initApi } from './api.js';
import AdminPage from './AdminPage.vue';
import TriagePanel from './TriagePanel.vue';

export default definePlugin({
	name: 'abuse-triage',

	// ページは setup ではなくここで宣言する。ルーターはモジュール読み込み時に
	// 現在の URL を解決するので、setup で登録すると直接開いたときに 404 になる。
	pages: [
		{
			path: '/',
			component: AdminPage,
			admin: true,
			navTitle: '通報の一次整理',
			navIcon: 'ti ti-sparkles',
		},
	],

	setup(host) {
		initApi(host.api);

		// 通報のカードの本文の下に出す。モデレーターが判断するその場所に
		// 材料を置くため。描画されることは権限の保証ではないので、ルートは
		// サーバー側でモデレーターかを確かめている。
		host.slot('admin:abuse-report', { component: TriagePanel });
	},
});
