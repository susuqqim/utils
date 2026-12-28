package panel

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"path/filepath"
	"strings"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/pool"
	"workbuddy2api/internal/upstream"
)

// cockpitAccount 映射 cockpit tools 导出格式的单个账号。
type cockpitAccount struct {
	ID           string `json:"id"`
	Email        string `json:"email"`
	UID          string `json:"uid"`
	Nickname     string `json:"nickname"`
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	TokenType    string `json:"token_type"`
	ExpiresAt    int64  `json:"expires_at"`
	Domain       string `json:"domain"`
	// Realm 可选：部分导出带 realm（cn/global）。缺省/非法值一律回落 domain 推断，
	// 避免第三方把空串或任意字符串写进 auth 文件。
	Realm          string `json:"realm"`
	DosageNotify   string `json:"dosage_notify_code"`
	PaymentType    string `json:"payment_type"`
	Status         string `json:"status"`
	UsageUpdatedAt int64  `json:"usage_updated_at"`
	LastCheckin    int64  `json:"last_checkin_time"`
	CheckinStreak  int    `json:"checkin_streak"`
	CreatedAt      int64  `json:"created_at"`
	LastUsed       int64  `json:"last_used"`
}

// importCockpit 接收 cockpit tools 导出的 JSON 文件，批量导入账号到池中。
//
//	POST /panel/api/import/cockpit
//	Content-Type: multipart/form-data
//	Body: file=<json>
//
// 返回 {ok, total, imported, skipped, errors}。
func (p *Panel) importCockpit(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		writeErr(w, http.StatusBadRequest, "parse form: "+err.Error())
		return
	}
	file, _, err := r.FormFile("file")
	if err != nil {
		writeErr(w, http.StatusBadRequest, "missing file field: "+err.Error())
		return
	}
	defer file.Close()

	raw, err := io.ReadAll(file)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "read file: "+err.Error())
		return
	}

	var accounts []cockpitAccount
	if err := json.Unmarshal(raw, &accounts); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	if len(accounts) == 0 {
		writeErr(w, http.StatusBadRequest, "empty accounts array")
		return
	}

	var total, imported, skipped int
	var errs []string

	for _, acc := range accounts {
		a, realm, err := cockpitAuthFrom(acc, p.cfg.AuthDir)
		if err != nil {
			skipped++
			errs = append(errs, err.Error())
			continue
		}
		uid := a.UID

		if err := p.cfg.Pool.InstallLogin(a); err != nil {
			skipped++
			errs = append(errs, fmt.Sprintf("uid=%s: save auth failed: %v", uid, err))
			continue
		}

		p.cfg.Pool.Revive(uid)
		if p.cfg.Upstream != nil {
			p.cfg.Upstream.ClearResourceScanPause()
		}

		// 顺带签到/激活（幂等；失败仅记日志，不阻断导入）。
		if realm == "global" {
			if activated, err := p.cfg.Upstream.GlobalCompleteRegistration(a); err != nil {
				log.Printf("panel: import global 注册激活 uid=%s: %v", uid, err)
			} else if activated {
				log.Printf("panel: import global 注册激活 uid=%s 完成", uid)
			}
			if claimed, err := p.cfg.Upstream.ClaimTrial(a); err != nil {
				log.Printf("panel: import global trial uid=%s: %v", uid, err)
			} else if claimed {
				log.Printf("panel: import global trial uid=%s 已领", uid)
			}
		} else {
			if err := p.cfg.Upstream.DailyCheckin(a); err != nil {
				if upstream.IsAlreadyCheckin(err) {
					// 幂等已签：照样记「今日已签」，不当失败。
					p.cfg.Pool.NoteCheckin(uid, "already")
				} else {
					log.Printf("panel: import checkin uid=%s: %v", uid, err)
				}
			} else {
				p.cfg.Pool.NoteCheckin(uid, "ok")
			}
		}
		// 初始余额走带到期明细的接口：导入即得到快过期积分与最早到期信息，
		// 面板到期提醒不必等首轮余额刷新；失败回落 UserResource 只补余额。
		if detail, err := p.cfg.Upstream.ResourceDetail(a); err == nil && detail != nil {
			pkgs := make([]pool.PackageItem, 0, len(detail.PackageList))
			for _, pkg := range detail.PackageList {
				pkgs = append(pkgs, pool.PackageItem{Remain: pkg.Remain, Expire: pkg.Expire})
			}
			p.cfg.Pool.UpdateResourceDetail(uid, detail.Remain, detail.EarliestExpire,
				detail.Urgent24hRemain, detail.Urgent72hRemain, pkgs...)
			p.cfg.Pool.ReenableIfCredits(uid, detail.Remain, detail.Size)
		} else if rm, tt, uerr := p.cfg.Upstream.UserResource(a); uerr == nil {
			p.cfg.Pool.ReenableIfCredits(uid, rm, tt)
		}

		imported++
	}

	if imported > 0 {
		// 可用账号集变了：失效积分构成缓存，避免 TTL 内页面仍展示旧集合。
		p.invalidatePackagesCache()
	}

	total = len(accounts)
	log.Printf("panel: cockpit import finished total=%d imported=%d skipped=%d", total, imported, skipped)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"total":    total,
		"imported": imported,
		"skipped":  skipped,
		"errors":   errs,
	})
}

// cockpitAuthFrom 把一条 cockpit 导出记录归一化为待落盘的 *auth.Auth，并返回归一化 realm。
// 纯函数：不触网、不落盘（realm backfill 只改内存字段，写文件由调用方 SaveAtomic）。
// 抽出来的目的：单测能覆盖 expires_at 单位与 realm 解析，不必真的打上游签到。
//
// expires_at 的口径：cockpit 不同版本分别写秒或毫秒，统一走 auth.NormalizeExpiresAt；
// 缺失/0/负数一律保持 0（未知），交给 NeedsRefresh 触发 refresh 补齐真实到期时间。
// **不再**伪造 "+365 天"——那会把错误信息写进 auth 文件，面板永远看不到"凭证需刷新"。
func cockpitAuthFrom(acc cockpitAccount, authDir string) (*auth.Auth, string, error) {
	uid := strings.TrimSpace(acc.UID)
	at := strings.TrimSpace(acc.AccessToken)
	rt := strings.TrimSpace(acc.RefreshToken)
	if uid == "" || at == "" || rt == "" {
		return nil, "", fmt.Errorf("missing required fields (id=%s)", acc.ID)
	}
	if !validImportUID(uid) {
		return nil, "", fmt.Errorf("invalid uid (id=%s)", acc.ID)
	}

	expiresAt := auth.NormalizeExpiresAt(acc.ExpiresAt)

	nickname := acc.Nickname
	if strings.TrimSpace(nickname) == "" {
		nickname = acc.Email
	}

	a := &auth.Auth{
		AccessToken:  at,
		RefreshToken: rt,
		ExpiresAt:    expiresAt,
		Domain:       acc.Domain,
		UID:          uid,
		Nickname:     nickname,
		FilePath:     filepath.Join(authDir, fmt.Sprintf("workbuddy-%s.json", uid)),
	}

	// realm：显式 cn/global 优先（ResolveRealm 口径），缺省/非法值回落 domain 后缀推断。
	explicit := strings.ToLower(strings.TrimSpace(acc.Realm))
	if explicit != "cn" && explicit != "global" {
		explicit = ""
	}
	realm := auth.ResolveRealm(explicit, acc.Domain)
	switch {
	case realm == "global":
		// 显式 global 或 domain 指向 workbuddy.ai 家族：直接写 realm=global，
		// 不依赖 BackfillRealm 的 domain 推断（两者口径一致，但显式写更不易漂移）。
		if _, err := auth.BackfillRealmFor(a, "global"); err != nil {
			return nil, "", fmt.Errorf("uid=%s: set realm failed: %v", uid, err)
		}
	case explicit == "cn":
		// 显式 cn：落盘标记写 cn（导出方明确说国内版时以它为准）。
		// 注记：auth.Realm() 对 global **域名**仍判 global（既有语义，本次不改，也不影响
		// 导入当次的签到/激活通道选择——那用的是本函数返回的 realm）。
		if _, err := auth.BackfillRealmFor(a, "cn"); err != nil {
			return nil, "", fmt.Errorf("uid=%s: set realm failed: %v", uid, err)
		}
	default:
		// 无显式 realm 且非 global：由 Auth 按 domain 自行回落（空 domain → cn）。
		_, _ = a.BackfillRealm()
	}
	return a, realm, nil
}

// validImportUID 校验导入 uid 是否可用于拼文件名（同 login.go validUID 口径）。
func validImportUID(uid string) bool {
	if uid == "" || len(uid) > 64 {
		return false
	}
	for _, c := range uid {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_':
		default:
			return false
		}
	}
	return true
}
