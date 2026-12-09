/*
 * SPDX-FileCopyrightText: Elythia-Network
 * SPDX-License-Identifier: AGPL-3.0-only
 */

let call: <T>(endpoint: string, params?: Record<string, unknown>) => Promise<T>;

/** Called once from the plugin's setup. */
export function initApi(fn: typeof call): void {
	call = fn;
}

export function api<T>(path: string, params: Record<string, unknown> = {}): Promise<T> {
	return call<T>(`plugin/abuse-triage/${path}`, params);
}

export function errorMessage(err: unknown): string {
	return (err as { message?: string } | null)?.message ?? '失敗しました';
}

export type Settings = {
	enabled: boolean;
	model: string;
	moderatorId: string;
	dailyLimit: number;
	sendFollowers: boolean;
	sendSpecified: boolean;
};

export type Price = {
	input: number;
	cacheWrite: number;
	cacheRead: number;
	output: number;
};

export type ModelOption = {
	id: string;
	label: string;
	price: Price;
};

export type State = {
	settings: Settings;
	models: ModelOption[];
	canEdit: boolean;
	moderator: { id: string; username: string; valid: boolean } | null;
	usage: {
		calls24h: number;
		calls30d: number;
		costUsd30d: number;
		outcomes: Record<string, number>;
	};
};

export type Result = {
	summary: string;
	severity: 'none' | 'low' | 'medium' | 'high' | 'critical';
	suggestedAction: string;
	matchedRules: { rule: number; text: string; reason: string }[];
	evidence: { noteId: string; reason: string }[];
	rationale: string;
};

export type Row = {
	reportId: string;
	status: 'none' | 'running' | 'retry' | 'done' | 'failed' | 'skipped';
	reason: string;
	model: string;
	result: Result | null;
	finishedAt: string | null;
};

const SEVERITY_LABELS: Record<string, string> = {
	none: '問題なし',
	low: '低',
	medium: '中',
	high: '高',
	critical: '重大',
};

export function severityLabel(s: string): string {
	return SEVERITY_LABELS[s] ?? s;
}

const ACTION_LABELS: Record<string, string> = {
	no_action: '対応不要',
	warn: '注意する',
	delete_notes: '投稿を削除する',
	silence: 'サイレンスする',
	suspend: '凍結する',
	needs_human_review: '人が詳しく確認する',
};

export function actionLabel(a: string): string {
	return ACTION_LABELS[a] ?? a;
}

const REASON_LABELS: Record<string, string> = {
	disabled: '一次整理は無効です',
	not_configured: '通報を読むモデレーターが設定されていません',
	no_api_key: 'APIキーが設定されていません',
	limit: '1日の上限に達したため、整理していません',
	report_not_found: '通報を読めませんでした',
	refusal: 'モデルが整理を断りました',
	truncated: '出力が長すぎて途中で切れました',
	invalid_output: 'モデルの出力が決まった形ではありませんでした',
	api_error: 'Claude APIがエラーを返しました',
	transient: '一時的な失敗のため、整理できていません',
	interrupted: '整理の途中で中断されました',
};

export function reasonLabel(r: string): string {
	return REASON_LABELS[r] ?? r;
}

/** Formats USD with enough digits for small amounts. */
export function usd(v: number): string {
	if (v === 0) return '$0';
	if (v < 0.01) return `$${v.toFixed(4)}`;
	return `$${v.toFixed(2)}`;
}
