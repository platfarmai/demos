// Package channel 定义通用「收 · 付 · 退 · 查」四合一支付渠道驱动契约。
// 遵循金融级状态铁律：网络超时、5xx 或查无此单统一返回 StateWaiting / error，绝不伪造终态；
// 仅当上游明确返回终态且验签通过时才推进为 StateSuccess / StateFail / StateClosed。
package channel

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	StateWaiting = "WAITING"
	StateSuccess = "SUCCESS"
	StateFail    = "FAIL"
	StateClosed  = "CLOSED"
)

type FieldSpec struct {
	Key         string `json:"key"`
	Label       string `json:"label"`
	Required    bool   `json:"required"`
	Secret      bool   `json:"secret"`
	Multiline   bool   `json:"multiline,omitempty"`
	Placeholder string `json:"placeholder,omitempty"`
	Hint        string `json:"hint,omitempty"`
}

type DriverMeta struct {
	IfCode         string      `json:"ifCode"`
	Title          string      `json:"title"`
	Region         string      `json:"region"` // global | cn | dev
	Desc           string      `json:"desc"`
	Ways           []string    `json:"ways"`
	ParamsOptional bool        `json:"paramsOptional"`
	SupportsPayout bool        `json:"supportsPayout"`
	Fields         []FieldSpec `json:"fields"`
}

type PayInput struct {
	OrderNo    string
	WayCode    string
	Amount     int64  // 最小货币单位（如 CNY 分 / USD cents）
	Currency   string // CNY | USD | EUR | HKD | JPY ...
	Subject    string
	Body       string
	ClientIP   string
	NotifyURL  string
	ReturnURL  string
	ExpireAt   time.Time
	Extra      map[string]string
	Config     map[string]string
	PublicBase string
}

type PayResult struct {
	State          string            `json:"state"`
	ChannelOrderNo string            `json:"channelOrderNo,omitempty"`
	PayURL         string            `json:"payUrl,omitempty"`
	Credential     map[string]string `json:"credential,omitempty"`
	PaidAmount     int64             `json:"paidAmount,omitempty"`
	ErrMsg         string            `json:"errMsg,omitempty"`
}

type QueryOrderInput struct {
	OrderNo        string
	ChannelOrderNo string
	Amount         int64
	Currency       string
	Config         map[string]string
}

type RefundInput struct {
	RefundNo       string
	OrderNo        string
	ChannelOrderNo string
	PayAmount      int64
	RefundAmount   int64
	Currency       string
	Reason         string
	NotifyURL      string
	Config         map[string]string
}

type RefundResult struct {
	State           string `json:"state"`
	ChannelRefundNo string `json:"channelRefundNo,omitempty"`
	ErrMsg          string `json:"errMsg,omitempty"`
}

type QueryRefundInput struct {
	RefundNo        string
	OrderNo         string
	ChannelRefundNo string
	Config          map[string]string
}

type TransferInput struct {
	TransferNo   string
	Amount       int64
	Currency     string
	PayeeType    string // EMAIL | STRIPE_ACCOUNT | WX_OPENID | ALIPAY_LOGON_ID
	PayeeAccount string
	PayeeName    string
	Remark       string
	Config       map[string]string
}

type TransferResult struct {
	State             string `json:"state"`
	ChannelTransferNo string `json:"channelTransferNo,omitempty"`
	ErrMsg            string `json:"errMsg,omitempty"`
}

type QueryTransferInput struct {
	TransferNo        string
	ChannelTransferNo string
	Config            map[string]string
}

type NotifyEvent struct {
	Kind            string // pay | refund
	OrderNo         string
	RefundNo        string
	ChannelNo       string
	State           string
	Amount          int64
	AckStatus       int
	AckContentType  string
	AckBody         string
}

type Driver interface {
	Meta() DriverMeta
	Pay(ctx context.Context, in PayInput) (PayResult, error)
	QueryOrder(ctx context.Context, in QueryOrderInput) (PayResult, error)
	CloseOrder(ctx context.Context, in QueryOrderInput) error
	Refund(ctx context.Context, in RefundInput) (RefundResult, error)
	QueryRefund(ctx context.Context, in QueryRefundInput) (RefundResult, error)
	Transfer(ctx context.Context, in TransferInput) (TransferResult, error)
	QueryTransfer(ctx context.Context, in QueryTransferInput) (TransferResult, error)
	ParseNotify(r *http.Request, cfg map[string]string) (NotifyEvent, error)
}

var (
	regMu    sync.RWMutex
	drivers  = map[string]Driver{}
	directHC = &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{Proxy: nil}}
	proxyHCs sync.Map
)

func Register(d Driver) {
	regMu.Lock()
	defer regMu.Unlock()
	code := d.Meta().IfCode
	if _, exists := drivers[code]; exists {
		panic("duplicate pay driver: " + code)
	}
	drivers[code] = d
}

func Get(ifCode string) (Driver, error) {
	regMu.RLock()
	defer regMu.RUnlock()
	d, ok := drivers[strings.ToLower(strings.TrimSpace(ifCode))]
	if !ok {
		return nil, fmt.Errorf("未知支付渠道 %q", ifCode)
	}
	return d, nil
}

func AllMetas() []DriverMeta {
	regMu.RLock()
	defer regMu.RUnlock()
	order := map[string]int{"stripe": 1, "paypal": 2, "wxpay": 3, "alipay": 4, "epay": 5, "sandbox": 6}
	out := make([]DriverMeta, 0, len(drivers))
	for _, d := range drivers {
		out = append(out, d.Meta())
	}
	sort.Slice(out, func(i, j int) bool {
		oi, oj := order[out[i].IfCode], order[out[j].IfCode]
		if oi == 0 {
			oi = 99
		}
		if oj == 0 {
			oj = 99
		}
		if oi != oj {
			return oi < oj
		}
		return out[i].IfCode < out[j].IfCode
	})
	return out
}

// HTTPClientForURL 智能出网分流：国内微信/支付宝及本地测试地址强制直连；Stripe/PayPal 自动复用平台 PF_OUTBOUND_PROXY。
func HTTPClientForURL(targetURL string) *http.Client {
	u, err := url.Parse(strings.TrimSpace(targetURL))
	if err != nil {
		return directHC
	}
	host := strings.ToLower(u.Hostname())
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".cn") ||
		strings.Contains(host, "weixin.qq.com") || strings.Contains(host, "alipay.com") {
		return directHC
	}
	if ip := net.ParseIP(host); ip != nil && (ip.IsLoopback() || ip.IsPrivate()) {
		return directHC
	}
	for _, k := range []string{"PF_OUTBOUND_PROXY", "HTTPS_PROXY", "HTTP_PROXY"} {
		if raw := strings.TrimSpace(os.Getenv(k)); raw != "" {
			if pu, perr := url.Parse(raw); perr == nil && pu.Hostname() != "" {
				if cached, ok := proxyHCs.Load(pu.String()); ok {
					return cached.(*http.Client)
				}
				hc := &http.Client{
					Timeout:   20 * time.Second,
					Transport: &http.Transport{Proxy: http.ProxyURL(pu)},
				}
				actual, _ := proxyHCs.LoadOrStore(pu.String(), hc)
				return actual.(*http.Client)
			}
		}
	}
	return directHC
}

// FormatMinorToDecimal 将最小货币单位（如 1250 分）格式化为两位小数字符串 "12.50"（零小数币种 JPY/KRW 原样返回整数）。
func FormatMinorToDecimal(amount int64, currency string) string {
	switch strings.ToUpper(strings.TrimSpace(currency)) {
	case "JPY", "KRW", "VND":
		return fmt.Sprintf("%d", amount)
	default:
		sign := ""
		if amount < 0 {
			sign = "-"
			amount = -amount
		}
		return fmt.Sprintf("%s%d.%02d", sign, amount/100, amount%100)
	}
}

// ParseDecimalToMinor 将金额字符串（如 "19.90"）无损解析为最小货币单位整数（如 1990）。
func ParseDecimalToMinor(val string, currency string) (int64, error) {
	s := strings.TrimSpace(val)
	if s == "" || strings.HasPrefix(s, "-") {
		return 0, fmt.Errorf("invalid amount %q", val)
	}
	s = strings.TrimPrefix(s, "+")
	switch strings.ToUpper(strings.TrimSpace(currency)) {
	case "JPY", "KRW", "VND":
		if idx := strings.IndexByte(s, '.'); idx >= 0 {
			frac := s[idx+1:]
			for i := 0; i < len(frac); i++ {
				if frac[i] != '0' {
					return 0, fmt.Errorf("fractional amount %q invalid for %s", val, currency)
				}
			}
			s = s[:idx]
		}
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil || n <= 0 {
			return 0, fmt.Errorf("invalid amount %q", val)
		}
		return n, nil
	default:
		wholeStr := s
		fracStr := ""
		if idx := strings.IndexByte(s, '.'); idx >= 0 {
			wholeStr = s[:idx]
			fracStr = s[idx+1:]
			if strings.Contains(fracStr, ".") {
				return 0, fmt.Errorf("invalid amount %q", val)
			}
			if len(fracStr) > 2 {
				for i := 2; i < len(fracStr); i++ {
					if fracStr[i] != '0' {
						return 0, fmt.Errorf("too many decimal places in %q", val)
					}
				}
				fracStr = fracStr[:2]
			}
		}
		if wholeStr == "" {
			wholeStr = "0"
		}
		for len(fracStr) < 2 {
			fracStr += "0"
		}
		whole, err := strconv.ParseInt(wholeStr, 10, 64)
		if err != nil || whole < 0 {
			return 0, fmt.Errorf("invalid whole amount %q", val)
		}
		frac, err := strconv.ParseInt(fracStr, 10, 64)
		if err != nil || frac < 0 || frac >= 100 {
			return 0, fmt.Errorf("invalid fractional amount %q", val)
		}
		total := whole*100 + frac
		if total <= 0 {
			return 0, fmt.Errorf("non-positive amount %q", val)
		}
		return total, nil
	}
}
