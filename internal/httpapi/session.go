package httpapi

import (
	"context"
	"encoding/json"
	"github.com/KrumiChan/CatPjt-TranslaCat-wordbook/internal/wordbook"
	"io"
	"net/http"
	"time"
)

// Verifier は公開プロフィールの照合から認証済みの所有者を解決する。
type Verifier func(*http.Request) (int64, error)

// VerifySession は既存 BE の公開プロフィールでアクセストークンを照合する
// verifier を返す。照合に成功するとアカウント ID を返す。
// 認証不可は authRequired、照合先への接続や応答の異常は unavailable で通知する。
func VerifySession(client *http.Client, endpoint string) Verifier {
	return func(in *http.Request) (int64, error) {
		// 認証ヘッダーが無い場合は、既存 BE に問い合わせず認証を要求する。
		authorization := in.Header.Get("Authorization")
		if authorization == "" {
			return 0, wordbook.Failure{Code: "AUTH_REQUIRED"}
		}

		// 呼び出し元のキャンセルを引き継ぎ、BE への照会に 3 秒の上限を設ける。
		ctx, cancel := context.WithTimeout(in.Context(), 3*time.Second)
		defer cancel()

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return 0, wordbook.Failure{Code: "TEMPORARILY_UNAVAILABLE"}
		}
		req.Header.Set("Authorization", authorization)
		resp, err := client.Do(req)
		if err != nil {
			return 0, wordbook.Failure{Code: "TEMPORARILY_UNAVAILABLE"}
		}
		defer resp.Body.Close()

		// BE が認証・アクセスを拒否した場合は、照合先の障害と区別する。
		if resp.StatusCode == 401 || resp.StatusCode == 403 {
			return 0, wordbook.Failure{Code: "AUTH_REQUIRED"}
		}

		// HTTP 成功応答だけをサイズ制限付きで解釈し、必要な識別子だけを受け取る。
		var session struct {
			ResultCode int `json:"resultCode"`
			Body       struct {
				ID int64 `json:"userId"`
			} `json:"body"`
		}
		if resp.StatusCode != 200 ||
			json.NewDecoder(io.LimitReader(resp.Body, 128<<10)).Decode(&session) != nil {
			return 0, wordbook.Failure{Code: "TEMPORARILY_UNAVAILABLE"}
		}

		// プロフィールの業務結果が成功し、正の ID が返った場合にだけ照合を成立させる。
		if session.ResultCode != 200 || session.Body.ID <= 0 {
			return 0, wordbook.Failure{Code: "AUTH_REQUIRED"}
		}
		return session.Body.ID, nil
	}
}
