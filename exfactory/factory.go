// Package exfactory 根据已保存的交易所凭证构造对应的 exchange.Exchange 实例。
// 单独成包是为了让 main（启动时恢复连接）和 server（Web 界面绑定/切换时）
// 复用同一份构造逻辑，避免出现两处不一致的实现。
package exfactory

import (
	"fmt"

	"gridbot/exchange"
	"gridbot/store"
)

// SupportedExchangeTypes 是当前支持通过 Web 界面绑定的真实交易所类型
var SupportedExchangeTypes = []string{"binance_futures", "binance_spot", "okx", "okx_spot"}

// Build 根据凭证构造交易所实例
func Build(cred store.ExchangeCredential) (exchange.Exchange, error) {
	switch cred.ExchangeType {
	case "binance_futures":
		ex := exchange.NewBinanceFuturesExchange(cred.APIKey, cred.APISecret, cred.Testnet)
		ex.HedgeMode = cred.HedgeMode
		return ex, nil
	case "binance_spot":
		return exchange.NewBinanceSpotExchange(cred.APIKey, cred.APISecret, cred.Testnet), nil
	case "okx":
		ex := exchange.NewOKXExchange(cred.APIKey, cred.APISecret, cred.Passphrase, cred.Testnet)
		if cred.HedgeMode {
			ex.PositionMode = "long_short"
		} else {
			ex.PositionMode = "net"
		}
		return ex, nil
	case "okx_spot":
		return exchange.NewOKXSpotExchange(cred.APIKey, cred.APISecret, cred.Passphrase, cred.Testnet), nil
	default:
		return nil, fmt.Errorf("不支持的交易所类型: %s（当前支持: %v）", cred.ExchangeType, SupportedExchangeTypes)
	}
}

// BuildAccount 根据“多账号”里的一个真实账号构造交易所实例。
// 机器人账号一律是实盘 API、一律要求双向持仓（新策略同时持有多空）。
func BuildAccount(a store.TradingAccount) (exchange.Exchange, error) {
	switch a.ExchangeType {
	case "binance_futures":
		ex := exchange.NewBinanceFuturesExchange(a.APIKey, a.APISecret, false)
		ex.HedgeMode = true
		return ex, nil
	case "okx":
		ex := exchange.NewOKXExchange(a.APIKey, a.APISecret, a.Passphrase, false)
		ex.PositionMode = "long_short"
		return ex, nil
	default:
		return nil, fmt.Errorf("机器人账号暂不支持的交易所类型: %s（支持 binance_futures / okx）", a.ExchangeType)
	}
}

// PublicReader 返回某个交易所的只读行情通道：不带任何 Key 的适配器，只会调用公开的行情/规则接口。
// 小金库机器人用它读取交易对规则和 K 线，不会也不能下单。
func PublicReader(exchangeType string) (exchange.Exchange, error) {
	switch exchangeType {
	case "", "binance_futures":
		return exchange.NewBinanceFuturesExchange("", "", false), nil
	case "okx":
		return exchange.NewOKXExchange("", "", "", false), nil
	default:
		return nil, fmt.Errorf("不支持的交易所类型: %s", exchangeType)
	}
}

// IsSupported 判断某个交易所类型字符串是否受支持
func IsSupported(exchangeType string) bool {
	for _, t := range SupportedExchangeTypes {
		if t == exchangeType {
			return true
		}
	}
	return false
}
