package controller

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"github.com/stripe/stripe-go/v81"
	"gorm.io/gorm"
)

func TestStripePaymentAndRetryUseCheckoutSessionID(t *testing.T) {
	confirmPaymentComplianceForTest(t)
	previousDB := model.DB
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.TopUp{}))
	model.DB = db
	t.Cleanup(func() { model.DB = previousDB })
	user := model.User{Username: "stripe-merge-test", Group: "default"}
	require.NoError(t, db.Create(&user).Error)

	apiKey, webhookSecret, priceID := setting.StripeApiSecret, setting.StripeWebhookSecret, setting.StripePriceId
	unitPrice, minTopUp := setting.StripeUnitPrice, setting.StripeMinTopUp
	displayType := operation_setting.GetGeneralSetting().QuotaDisplayType
	discounts := operation_setting.GetPaymentSetting().AmountDiscount
	groupRatio := common.TopupGroupRatio2JSONString()
	serverAddress := system_setting.ServerAddress
	t.Cleanup(func() {
		setting.StripeApiSecret, setting.StripeWebhookSecret, setting.StripePriceId = apiKey, webhookSecret, priceID
		setting.StripeUnitPrice, setting.StripeMinTopUp = unitPrice, minTopUp
		operation_setting.GetGeneralSetting().QuotaDisplayType = displayType
		operation_setting.GetPaymentSetting().AmountDiscount = discounts
		require.NoError(t, common.UpdateTopupGroupRatioByJSONString(groupRatio))
		system_setting.ServerAddress = serverAddress
	})
	setting.StripeApiSecret, setting.StripeWebhookSecret, setting.StripePriceId = "sk_test_mock", "whsec_mock", "price_mock"
	setting.StripeUnitPrice, setting.StripeMinTopUp = 1, 1
	operation_setting.GetGeneralSetting().QuotaDisplayType = operation_setting.QuotaDisplayTypeUSD
	operation_setting.GetPaymentSetting().AmountDiscount = map[int]float64{100: 0.97}
	require.NoError(t, common.UpdateTopupGroupRatioByJSONString(`{"default":1}`))
	system_setting.ServerAddress = "https://gateway.example"

	forms := make(chan url.Values, 2)
	var sequence atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost || req.URL.Path != "/v1/checkout/sessions" || req.ParseForm() != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		forms <- req.PostForm
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":"cs_test_%d","url":"https://checkout.stripe.com/test"}`, sequence.Add(1))
	}))
	defer server.Close()
	previousBackend := stripe.GetBackend(stripe.APIBackend)
	stripe.SetBackend(stripe.APIBackend, stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{
		URL: stripe.String(server.URL), HTTPClient: server.Client(), MaxNetworkRetries: stripe.Int64(0),
	}))
	t.Cleanup(func() { stripe.SetBackend(stripe.APIBackend, previousBackend) })

	createRequest := func(body string) (*gin.Context, *httptest.ResponseRecorder) {
		rec := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(rec)
		ctx.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		ctx.Request.Header.Set("Content-Type", "application/json")
		ctx.Set("id", user.Id)
		return ctx, rec
	}
	ctx, rec := createRequest("")
	stripeAdaptor.RequestPay(ctx, &StripePayRequest{Amount: 100, PaymentMethod: model.PaymentMethodStripe})
	require.Contains(t, rec.Body.String(), stripeTradeNo("cs_test_1"))
	first := model.GetTopUpByTradeNo(stripeTradeNo("cs_test_1"))
	require.NotNil(t, first)
	require.EqualValues(t, 100, first.Amount)
	require.EqualValues(t, 97, first.Money)
	require.Equal(t, common.TopUpStatusPending, first.Status)

	ctx, rec = createRequest(fmt.Sprintf(`{"trade_no":%q}`, first.TradeNo))
	RetryStripePay(ctx)
	require.Contains(t, rec.Body.String(), stripeTradeNo("cs_test_2"))
	retry := model.GetTopUpByTradeNo(stripeTradeNo("cs_test_2"))
	require.NotNil(t, retry)
	require.Equal(t, first.Amount, retry.Amount)
	require.Equal(t, first.Money, retry.Money)
	require.Equal(t, common.TopUpStatusExpired, model.GetTopUpByTradeNo(first.TradeNo).Status)
	for range 2 {
		form := <-forms
		require.Empty(t, form.Get("client_reference_id"))
		require.Equal(t, "97", form.Get("line_items[0][quantity]"))
		require.NotEmpty(t, form.Get("cancel_url"))
	}
}

func TestGetStripePayMoneyAppliesAmountDiscount(t *testing.T) {
	originalUnitPrice := setting.StripeUnitPrice
	originalQuotaDisplayType := operation_setting.GetGeneralSetting().QuotaDisplayType
	originalDiscounts := make(map[int]float64, len(operation_setting.GetPaymentSetting().AmountDiscount))
	for k, v := range operation_setting.GetPaymentSetting().AmountDiscount {
		originalDiscounts[k] = v
	}
	originalTopupGroupRatio := common.TopupGroupRatio2JSONString()

	t.Cleanup(func() {
		setting.StripeUnitPrice = originalUnitPrice
		operation_setting.GetGeneralSetting().QuotaDisplayType = originalQuotaDisplayType
		operation_setting.GetPaymentSetting().AmountDiscount = originalDiscounts
		require.NoError(t, common.UpdateTopupGroupRatioByJSONString(originalTopupGroupRatio))
	})

	setting.StripeUnitPrice = 1
	operation_setting.GetGeneralSetting().QuotaDisplayType = operation_setting.QuotaDisplayTypeUSD
	operation_setting.GetPaymentSetting().AmountDiscount = map[int]float64{
		100: 0.97,
		200: 0,
	}
	require.NoError(t, common.UpdateTopupGroupRatioByJSONString(`{"default":1}`))

	require.InDelta(t, 97, getStripePayMoney(100, "default"), 0.000001)
	require.InDelta(t, 200, getStripePayMoney(200, "default"), 0.000001)
	require.InDelta(t, 50, getStripePayMoney(50, "default"), 0.000001)
}

func TestGetStripeCheckoutQuantity(t *testing.T) {
	originalUnitPrice := setting.StripeUnitPrice
	t.Cleanup(func() {
		setting.StripeUnitPrice = originalUnitPrice
	})

	t.Run("unit price one preserves pay money as quantity", func(t *testing.T) {
		setting.StripeUnitPrice = 1
		quantity, err := getStripeCheckoutQuantity(97)
		require.NoError(t, err)
		require.EqualValues(t, 97, quantity)
	})

	t.Run("unit price conversion preserves current behavior", func(t *testing.T) {
		setting.StripeUnitPrice = 8
		quantity, err := getStripeCheckoutQuantity(776)
		require.NoError(t, err)
		require.EqualValues(t, 97, quantity)
	})

	t.Run("rejects non integer checkout quantity", func(t *testing.T) {
		setting.StripeUnitPrice = 1
		_, err := getStripeCheckoutQuantity(96.03)
		require.Error(t, err)
	})

	t.Run("rejects invalid unit price", func(t *testing.T) {
		setting.StripeUnitPrice = 0
		_, err := getStripeCheckoutQuantity(97)
		require.Error(t, err)
	})
}

func TestValidateStripeTopUpPaidAmount(t *testing.T) {
	originalDB := model.DB
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.TopUp{}))
	model.DB = db
	t.Cleanup(func() {
		model.DB = originalDB
	})

	topUp := &model.TopUp{
		UserId:          1,
		Amount:          100,
		Money:           97,
		TradeNo:         "stripe-paid-amount-check",
		PaymentMethod:   model.PaymentMethodStripe,
		PaymentProvider: model.PaymentProviderStripe,
		Status:          common.TopUpStatusPending,
		CreateTime:      time.Now().Unix(),
	}
	require.NoError(t, topUp.Insert())

	require.NoError(t, validateStripeTopUpPaidAmount("stripe-paid-amount-check", "9700"))
	require.Error(t, validateStripeTopUpPaidAmount("stripe-paid-amount-check", "9600"))
}

func TestValidateStripeRedirectURLTrustsServerAddressDomain(t *testing.T) {
	originalServerAddress := system_setting.ServerAddress
	t.Cleanup(func() {
		system_setting.ServerAddress = originalServerAddress
	})
	system_setting.ServerAddress = "https://costrouter.ai"

	require.NoError(t, validateStripeRedirectURL("https://costrouter.ai/en/dashboard#wallet"))
	require.NoError(t, validateStripeRedirectURL("https://app.costrouter.ai/en/dashboard#wallet"))
	require.Error(t, validateStripeRedirectURL("https://fakecostrouter.ai/en/dashboard#wallet"))
	require.Error(t, validateStripeRedirectURL("javascript:alert(1)"))
}
