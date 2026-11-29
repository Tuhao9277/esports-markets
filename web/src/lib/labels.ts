import type { HaltReason, OrderStatus, Phase, Position, RejectCode, Side } from "../api/types";

export const PHASE_LABEL: Record<Phase, string> = {
  closed: "未开市",
  auction: "集合竞价",
  continuous: "连续竞价",
  break: "休市",
  halted: "停牌",
};

export const SESSION_LABEL = { main: "主盘", result: "赛果盘" } as const;

export const HALT_LABEL: Record<HaltReason, string> = {
  "": "停牌",
  pre_match: "赛前停牌",
  in_match: "比赛进行中",
  awaiting_settlement: "等待赛果确认",
  breaker_12: "触及 ±12%，停牌",
  breaker_20: "触及 ±20%，本盘段停牌",
  data_delay: "数据延迟，全市场停牌",
  player_event: "选手事件停牌",
  manual: "手动停牌",
  system: "系统停牌",
  delisting: "退市停牌",
};

export const STATUS_LABEL = {
  inquiry: "询价",
  new: "上市初期",
  normal: "正常",
  st: "ST",
  delisted: "已退市",
} as const;

export const POSITION_LABEL: Record<Position, string> = {
  top: "上单",
  jungle: "打野",
  mid: "中单",
  bot: "下路",
  support: "辅助",
};

export const SIDE_LABEL: Record<Side, string> = { buy: "买入", sell: "卖出" };

export const ORDER_TYPE_LABEL = { limit: "限价", market: "市价" } as const;

export const ORDER_STATUS_LABEL: Record<OrderStatus, string> = {
  new: "未成交",
  partially_filled: "部分成交",
  filled: "全部成交",
  canceled: "已撤单",
  rejected: "已拒绝",
};

export const REJECT_LABEL: Record<RejectCode, string> = {
  unknown_symbol: "标的不存在",
  not_trading: "当前不可交易",
  auction_limit_only: "集合竞价只接受限价单",
  no_cancel_window: "竞价结束前 1 分钟不可撤单",
  price_out_of_band: "报价超出价格笼子",
  invalid_tick: "报价不是最小变动价位",
  invalid_qty: "数量不合法",
  max_order_qty: "超过单笔上限",
  position_cap: "超过持仓上限",
  insufficient_funds: "可用积分不足",
  insufficient_position: "可卖数量不足",
  rate_limit: "下单过于频繁",
  self_trade: "不能与自己的挂单成交",
  restricted_account: "账户受限",
  duplicate_cl_ord_id: "重复的委托",
  no_liquidity: "对手方没有挂单",
};

export const TIER_LABEL: Record<string, string> = {
  worlds: "全球总决赛",
  msi: "MSI",
  playoffs: "季后赛",
  regular: "常规赛",
  cup: "杯赛",
  secondary: "次级联赛",
  showmatch: "表演赛",
};

export const REF_LABEL: Record<string, string> = {
  trade: "成交",
  fee: "手续费",
  grant: "注册赠予",
  rebate: "挂单返还",
  reserve_transfer: "储备划转",
  listing: "上市",
  delisting: "退市清算",
};

export const ALERT_KIND_LABEL: Record<string, string> = {
  surge: "急涨",
  plunge: "急跌",
  volume: "放量",
  limit_lock: "封板",
  limit_break: "开板",
  book_shift: "盘口突变",
  resume: "复牌",
  block_trade: "大单",
};

export const CONFIDENCE_LABEL = { high: "高", medium: "中", low: "低" } as const;

export function newClOrdId(): string {
  return `web-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 8)}`;
}
