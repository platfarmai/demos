package channel

import (
	"context"
	"fmt"
	"net/http"
	"strings"
)

func init() { Register(&sandboxDriver{}) }

type sandboxDriver struct{}

func (*sandboxDriver) Meta() DriverMeta {
	return DriverMeta{
		IfCode:         "sandbox",
		Title:          "Sandbox 模拟收银台",
		Region:         "dev",
		Desc:           "零配置内置联调渠道：生成可视化模拟收银页，支持一键模拟支付成功、退款与转账。",
		Ways:           []string{"SANDBOX_WEB"},
		ParamsOptional: true,
		SupportsPayout: true,
		Fields:         []FieldSpec{},
	}
}

func (*sandboxDriver) Pay(_ context.Context, in PayInput) (PayResult, error) {
	base := strings.TrimRight(in.PublicBase, "/")
	payURL := fmt.Sprintf("%s/api/pay/checkout/%s", base, in.OrderNo)
	return PayResult{
		State:          StateWaiting,
		ChannelOrderNo: "sbx_ord_" + in.OrderNo,
		PayURL:         payURL,
		Credential:     map[string]string{"checkoutUrl": payURL},
	}, nil
}

func (*sandboxDriver) QueryOrder(_ context.Context, in QueryOrderInput) (PayResult, error) {
	return PayResult{
		State:          StateWaiting,
		ChannelOrderNo: "sbx_ord_" + in.OrderNo,
	}, nil
}

func (*sandboxDriver) CloseOrder(_ context.Context, _ QueryOrderInput) error { return nil }

func (*sandboxDriver) Refund(_ context.Context, in RefundInput) (RefundResult, error) {
	return RefundResult{
		State:           StateSuccess,
		ChannelRefundNo: "sbx_ref_" + in.RefundNo,
	}, nil
}

func (*sandboxDriver) QueryRefund(_ context.Context, in QueryRefundInput) (RefundResult, error) {
	return RefundResult{
		State:           StateSuccess,
		ChannelRefundNo: "sbx_ref_" + in.RefundNo,
	}, nil
}

func (*sandboxDriver) Transfer(_ context.Context, in TransferInput) (TransferResult, error) {
	return TransferResult{
		State:             StateSuccess,
		ChannelTransferNo: "sbx_tr_" + in.TransferNo,
	}, nil
}

func (*sandboxDriver) QueryTransfer(_ context.Context, in QueryTransferInput) (TransferResult, error) {
	return TransferResult{
		State:             StateSuccess,
		ChannelTransferNo: "sbx_tr_" + in.TransferNo,
	}, nil
}

func (*sandboxDriver) ParseNotify(_ *http.Request, _ map[string]string) (NotifyEvent, error) {
	return NotifyEvent{}, fmt.Errorf("sandbox uses /api/pay/checkout/:orderNo interactive trigger")
}
