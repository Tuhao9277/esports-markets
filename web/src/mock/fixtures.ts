// The contract samples are the seed of the mock. They are the doc's own
// worked example (section 3.9), not real results and not BIN's real price.
import alertFx from "@contracts/fixtures/alert.json";
import depthFx from "@contracts/fixtures/depth.json";
import klineFx from "@contracts/fixtures/kline.json";
import referencePriceFx from "@contracts/fixtures/reference_price.json";
import settlementFx from "@contracts/fixtures/settlement.json";
import symbolViewFx from "@contracts/fixtures/symbol_view.json";
import tradeFx from "@contracts/fixtures/trade.json";
import marketConfig from "@config/market.json";
import type { Alert, DepthSnapshot, Kline, ReferencePrice, SettlementRecord, SymbolView, Trade } from "../api/types";

export const fixtures = {
  symbolView: symbolViewFx.example as SymbolView,
  depth: depthFx.example as DepthSnapshot,
  trade: tradeFx.example as Trade,
  kline: klineFx.example as Kline,
  referencePrice: referencePriceFx.example as ReferencePrice,
  settlement: settlementFx.example as SettlementRecord,
  alert: alertFx.example as Alert,
};

export const rules = marketConfig;

/** openapi.yaml, GET /symbols/{code}/alerts → disclaimer example. */
export const ALERT_DISCLAIMER = "异动解读基于公开赛事数据与盘口统计，仅为可能原因，不构成交易建议。";
