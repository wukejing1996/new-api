package middleware

import (
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/gin-gonic/gin"
)

var turnstileClient = &http.Client{
	Timeout: 10 * time.Second,
	CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

func TurnstileCheck() gin.HandlerFunc {
	return func(c *gin.Context) {
		if VerifyTurnstile(c) {
			c.Next()
		}
	}
}

// VerifyTurnstile validates the challenge without advancing the handler chain.
func VerifyTurnstile(c *gin.Context) bool {
	common.OptionMapRWMutex.RLock()
	enabled, secret := common.TurnstileCheckEnabled, common.TurnstileSecretKey
	common.OptionMapRWMutex.RUnlock()
	if !enabled {
		return true
	}
	token := strings.TrimSpace(c.Query("turnstile"))
	if token == "" {
		common.ApiErrorT(c, "Turnstile token is empty")
		c.Abort()
		return false
	}
	if !verifyTurnstile(c, secret, token) {
		common.ApiErrorT(c, "Turnstile verification failed, please refresh and try again!")
		c.Abort()
		return false
	}
	return true
}

func verifyTurnstile(c *gin.Context, secret, token string) bool {
	if strings.TrimSpace(secret) == "" || len(token) > 2048 {
		return false
	}
	form := url.Values{
		"secret":   {secret},
		"response": {token},
		"remoteip": {c.ClientIP()},
	}
	req, err := http.NewRequestWithContext(c.Request.Context(), http.MethodPost,
		"https://challenges.cloudflare.com/turnstile/v0/siteverify", strings.NewReader(form.Encode()))
	if err != nil {
		return false
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := turnstileClient.Do(req)
	if err != nil {
		common.SysError(common.LogText("Turnstile verification request failed"))
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		common.SysError(common.LogText("Turnstile verification returned HTTP %d", resp.StatusCode))
		return false
	}
	var result struct {
		Success bool `json:"success"`
	}
	return common.DecodeJsonBody(io.LimitReader(resp.Body, 64<<10), &result) == nil && result.Success
}
