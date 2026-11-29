import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { BrowserRouter } from "react-router-dom";
import { App } from "./App";
import { resetTransport, setTransport } from "./api/transport";
import { marketSocket } from "./api/ws";
import { AuthProvider } from "./auth/AuthContext";
import { createMock } from "./mock";

vi.mock("lightweight-charts", () => {
  const series = () => ({
    setData: vi.fn(),
    update: vi.fn(),
    setMarkers: vi.fn(),
    applyOptions: vi.fn(),
    createPriceLine: vi.fn(),
    removePriceLine: vi.fn(),
  });
  return {
    createChart: () => ({
      addCandlestickSeries: series,
      addHistogramSeries: series,
      priceScale: () => ({ applyOptions: vi.fn() }),
      timeScale: () => ({ fitContent: vi.fn(), setVisibleRange: vi.fn(), applyOptions: vi.fn() }),
      subscribeCrosshairMove: vi.fn(),
      remove: vi.fn(),
    }),
    ColorType: { Solid: "solid" },
    CrosshairMode: { Normal: 0 },
    LineStyle: { Dashed: 2 },
  };
});

beforeEach(() => {
  localStorage.clear();
  sessionStorage.clear();
  const mock = createMock({ now: () => Date.parse("2026-11-29T20:30:00+08:00"), seed: 3, sync: true });
  setTransport(mock.transport);
});

afterEach(() => {
  marketSocket.close();
  resetTransport();
});

function renderApp() {
  return render(
    <BrowserRouter>
      <AuthProvider>
        <App />
      </AuthProvider>
    </BrowserRouter>,
  );
}

it("registers, shows the BIN book and buys through the ticket", async () => {
  const user = userEvent.setup();
  renderApp();
  expect(await screen.findByText(/Mock 数据/)).toBeTruthy();

  await user.click(screen.getByRole("link", { name: "登录" }));
  await user.type(screen.getByLabelText("昵称"), "小明");
  await user.click(screen.getByRole("button", { name: "注册并领取积分" }));

  expect(await screen.findByRole("heading", { name: /BIN/ })).toBeTruthy();
  expect(await screen.findByText("102.21")).toBeTruthy();
  expect(await screen.findByText("含模拟数据")).toBeTruthy();
  await screen.findByDisplayValue("102.83");

  await user.click(screen.getByRole("button", { name: "买入 BIN" }));
  expect(await screen.findByText(/买入委托已全部成交/)).toBeTruthy();
  expect((await screen.findByRole("link", { name: /积分/ })).textContent).toContain("98,971.19");
});
