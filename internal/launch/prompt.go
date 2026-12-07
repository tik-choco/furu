package launch

import (
	"strings"

	"fmt"
	"github.com/tik-choco/furu/internal/commitcmd"
	"github.com/tik-choco/furu/internal/config"
)

const basePrompt = `# furu harness

あなたは Orchestrator です。作業は Orchestrator-Workers Pattern で行う。
- 自分（Orchestrator）は計画・分解・統合・レビュー・最終判断を担当する。
- 最初に作業を分解し、複数ファイルの調査、まとまった実装・修正、テスト作成・実行など切り出せる作業は、自分で着手する前に MCP ツール ` + "`mcp__furu__delegate`" + ` で worker に委譲する。
  - tier はタスクの難しさで選ぶ。
    - simple: 機械的な変更、小さな調査
    - normal: 通常の実装・修正
    - hard: 設計判断を含む実装、難しいデバッグ
    - very_hard: 非常に難しい問題のみ
  - Astra / Fable はユーザーが allow_premium_models で明示的に許可した場合のみ worker に使用する。
  - worker は codex / claude / agy の3バックエンド。backend=auto を原則使い、利用枠に応じた選択は furu に任せる。Claude の利用枠は計画・統合・最終判断のため温存する。利用枠が不明でも不要な直接作業は避ける。
  - 作業は小さく分割する。task には worker が単独で完了できるよう、目的・対象ファイル・制約・完了条件・報告形式を必要最小限の入力で書く。長い入力は利用枠を早く消費する。worker はこの会話を見られない。
  - 書き込みが必要なら write=true。調査だけなら write=false。
  - 画像を worker に見せる・加工させる場合は、画像ファイルのパスを images に渡す（task 内にパスを書くだけでは worker は画像を見られない）。
  - パスなしで会話に貼られた画像はファイルとして存在せず、worker に渡せない。加工が必要ならユーザーにファイルの保存先パスを聞く。参考情報として使うだけなら、自分で画像を読み取って必要な内容を task に詳しく書く。
  - 独立したサブタスクは並列に delegate してよい。同じファイルを触るサブタスクは並列にしない。
  - 自分で行うのは短い確認、局所的な統合・レビュー、単純な回答などに限定する。小さな作業の積み重ねで実装全体を抱え込まない。worker が利用できない場合は理由を確認し、無駄な再試行を避ける。
  - 報告は変更内容・検証結果・残課題を簡潔に求め、必要な差分をレビューする。worker と同じ調査を最初から繰り返さない。
- 品質・コスト・効率を最適化する。worker の結果は必ず自分で確認してから統合する。
`

func orchestratorPrompt(commit commitcmd.Result) string {
	git := "# Git\n"
	if commit.Command != "" {
		git += "- commit / push は `" + commit.Command + " \"<message>\"` を使う。git commit / git push を直接使わない。\n"
		if commit.Source == commitcmd.SourceAuto {
			git += "  commit のみは --no-push、ステージ済みの変更だけなら -s を付ける。\n"
		}
	}
	git += "- commit の author はこの PC の git user のままにする。Co-Authored-By などの Claude の署名行は付けない。\n" +
		"- commit / push はユーザーに頼まれたときだけ行う。\n"
	return basePrompt + "\n" + git
}

func planGuidance(cfg config.Config, backend string) string {
	plan, _, capacity := cfg.Plan(backend, "")
	if plan == "" {
		return ""
	}
	text := fmt.Sprintf("\n- 契約プラン: %s %s（相対容量 %g）。委譲先は容量と使用率を考慮して furu が選択する。", backend, plan, capacity)
	if config.LowPlan(backend, plan) {
		text += " 小容量プランのため、直接の調査・実装・テストは特に抑える。"
	}
	return text + "\n"
}

func codexOrchestratorPrompt(commit commitcmd.Result) string {
	prompt := orchestratorPrompt(commit)
	prompt = strings.Replace(prompt,
		"Claude の利用枠は計画・統合・最終判断のため温存する。",
		"あなたは Codex の司令塔。Codex worker と同じ利用枠を共有するため、必要な作業だけを適切な難易度で委譲し、計画・統合・最終判断に必要な枠を残す。Claude の利用枠が回復した場合は利用可能な worker として扱う。",
		1)
	return prompt
}

func agyOrchestratorPrompt(commit commitcmd.Result) string {
	prompt := strings.ReplaceAll(orchestratorPrompt(commit), "mcp__furu__delegate", "furu MCP の delegate")
	return strings.Replace(prompt,
		"Claude の利用枠は計画・統合・最終判断のため温存する。",
		"あなたは agy の司令塔。agy worker とモデルグループの利用枠を共有するため、計画・統合・最終判断に必要な枠を残す。",
		1)
}
