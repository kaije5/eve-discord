import { describe, expect, it } from "vitest";
import { bpToPercentText, figureWords, floorDiv, iskToHundredths, metricWords, percentToBp, percentWords, perHour, signedWords } from "./profitWords";
import { complete, partialFigure, signed, unknown, unknownSigned } from "./fixtures/profit";

describe("floorDiv", () => {
  it("rounds towards minus infinity, so a loss is never understated", () => {
    expect(floorDiv(7n, 2n)).toBe(3n);
    expect(floorDiv(-7n, 2n)).toBe(-4n);
    expect(floorDiv(-8n, 2n)).toBe(-4n);
    expect(floorDiv(-1n, 7200n)).toBe(-1n);
    expect(floorDiv(0n, 5n)).toBe(0n);
  });
});

describe("perHour", () => {
  it("is profit × 3,600 / seconds, floored, in exact integers", () => {
    expect(perHour(signed("700000"), "1200")).toBe("2100000");
    expect(perHour(signed("1"), "7")).toBe("514");
    expect(perHour(signed("-1"), "7200")).toBe("-1");
    // Far beyond 2^53: a float would lose digits here.
    expect(perHour(signed("9007199254740993"), "3600")).toBe("9007199254740993");
  });

  it("is unknown without a complete profit or a job time, never zero", () => {
    expect(perHour(unknownSigned(), "1200")).toBeNull();
    expect(perHour(signed("5"), null)).toBeNull();
    expect(perHour(signed("5"), "0")).toBeNull();
  });
});

describe("words for figures", () => {
  it("writes a complete amount exactly and an unknown one as the word with its reason", () => {
    expect(figureWords(complete("123456789"))).toBe("1,234,567.89 ISK");
    expect(figureWords(unknown("no_price"))).toBe("Unknown (no price collected yet)");
    expect(figureWords(partialFigure("300000", "4", "ladder_too_short"))).toBe(
      "At least 3,000.00 ISK for the priced part; 4 units have no price (the market has fewer units than needed)",
    );
  });

  it("writes a loss with a minus sign and a partial result as the priced part only", () => {
    expect(signedWords(signed("-250000"))).toBe("−2,500.00 ISK");
    expect(signedWords({ state: "partial", amount: null, priced: "300000", fresh: true, reasons: [] })).toBe("Priced part only: 3,000.00 ISK");
    expect(signedWords(unknownSigned("no_fee_rate"))).toBe("Unknown (no fee rate (skills not read))");
  });

  it("writes a metric with its unit, and a missing one as unknown with the reason", () => {
    expect(metricWords({ value: "1500000", reason: null }, "hour")).toBe("15,000.00 ISK/h");
    expect(metricWords({ value: "25000", reason: null }, "m3")).toBe("250.00 ISK/m³");
    expect(metricWords({ value: "5000", reason: null }, "margin")).toBe("50.00 %");
    expect(metricWords({ value: null, reason: "no_volume" }, "m3")).toBe("Unknown (the item has no volume)");
    expect(metricWords({ value: null, reason: null }, "hour")).toBe("Unknown");
  });
});

describe("percentWords", () => {
  it("is exact to two decimals, signed", () => {
    expect(percentWords("525")).toBe("5.25 %");
    expect(percentWords("5")).toBe("0.05 %");
    expect(percentWords("-2500")).toBe("−25.00 %");
    expect(percentWords("x")).toBe("Unknown");
  });
});

describe("what the pilot types", () => {
  it("reads a percentage into basis points and refuses anything else", () => {
    expect(percentToBp("5")).toBe(500);
    expect(percentToBp("5.25")).toBe(525);
    expect(percentToBp("5.2")).toBe(520);
    expect(percentToBp("0")).toBe(0);
    expect(percentToBp("5.255")).toBeNull();
    expect(percentToBp("-1")).toBeNull();
    expect(percentToBp("abc")).toBeNull();
    expect(percentToBp("")).toBeNull();
    expect(percentToBp("10001")).toBeNull();
  });

  it("writes basis points back the way they were typed", () => {
    expect(bpToPercentText(525)).toBe("5.25");
    expect(bpToPercentText(500)).toBe("5");
    expect(bpToPercentText(520)).toBe("5.2");
    expect(bpToPercentText(5)).toBe("0.05");
  });

  it("reads ISK into exact hundredths with optional separators and at most two decimals", () => {
    expect(iskToHundredths("1,234,567.89")).toBe("123456789");
    expect(iskToHundredths("1000")).toBe("100000");
    expect(iskToHundredths("0.5")).toBe("50");
    expect(iskToHundredths("12.345")).toBeNull();
    expect(iskToHundredths("1,23")).toBeNull();
    expect(iskToHundredths("0")).toBeNull();
    expect(iskToHundredths("-5")).toBeNull();
    expect(iskToHundredths("")).toBeNull();
    // Beyond 2^53 the digits stay exact.
    expect(iskToHundredths("90071992547409.93")).toBe("9007199254740993");
    expect(iskToHundredths("99999999999999999999")).toBeNull();
  });
});
