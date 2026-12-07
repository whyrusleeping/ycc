// TeX math in model text renders as Unicode (features/markdown/math.ts). The
// conversion vectors are mirrored in the iOS InlineMathTests.swift so both
// clients show the same text.
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import { Markdown } from "../src/features/markdown/Markdown";
import { matchMath, texToUnicode } from "../src/features/markdown/math";

const html = (md: string) => renderToStaticMarkup(<Markdown text={md} />);

describe("texToUnicode", () => {
  const vectors: [string, string][] = [
    ["\\ge 5", "≥ 5"],
    ["0.1\\text{–}48\\text{ h}", "0.1–48 h"],
    ["p < 0.05", "p < 0.05"],
    ["x^2 + y_{i}", "x² + yᵢ"],
    ["x^{n+1}", "xⁿ⁺¹"],
    ["e^{-\\lambda t}", "e^(−λ t)"],
    ["x_{t-1}", "xₜ₋₁"],
    ["\\frac{a+b}{c}", "(a+b)/c"],
    ["\\frac12", "½"],
    ["\\sqrt{2}", "√2"],
    ["\\sqrt{x + 1}", "√(x + 1)"],
    ["\\alpha\\beta \\Delta", "αβ Δ"],
    ["\\Delta = 0.42", "Δ = 0.42"],
    ["x_{ij}", "x_ij"],
    ["a\\cdot b", "a · b"],
    ["\\pm 0.3", "±0.3"],
    ["3\\times", "3×"],
    ["x\\to\\infty", "x → ∞"],
    ["90^\\circ", "90°"],
    ["\\mathbb{R}^n", "ℝⁿ"],
    ["\\log n", "log n"],
    ["\\max_i", "maxᵢ"],
    ["\\left( a \\right)", "(a)"],
    ["\\hat{\\beta}", "β̂"],
    ["\\not= 0", "≠ 0"],
    ["\\sum_{i=1}^{n} x_i", "∑ᵢ₌₁ⁿ xᵢ"],
    ["p_{\\text{Bluesky}}", "p_Bluesky"],
    ["50\\%", "50%"],
    ["\\unknown x", "\\unknown x"],
    ["\\textsc{abc}", "abc"],
  ];
  for (const [tex, want] of vectors) {
    it(tex, () => expect(texToUnicode(tex)).toBe(want));
  }
});

describe("matchMath", () => {
  it("takes TeX delimiters", () => {
    expect(matchMath("$\\ge 5$ prior")).toEqual({ raw: "$\\ge 5$", tex: "\\ge 5", display: false });
    expect(matchMath("$n$ items")?.tex).toBe("n");
    expect(matchMath("$$\n\\frac{a}{b}\n$$")?.display).toBe(true);
    expect(matchMath("\\(x^2\\) and")?.raw).toBe("\\(x^2\\)");
    expect(matchMath("\\[x = 1\\]")?.display).toBe(true);
  });

  it("leaves currency, shell variables and escaped parentheses alone", () => {
    expect(matchMath("$5 and $10")).toBeNull();
    expect(matchMath("$5/$6")).toBeNull();
    expect(matchMath("$HOME_DIR/$USER")).toBeNull();
    expect(matchMath("$PATH and $HOME")).toBeNull();
    expect(matchMath("$x$", "S")).toBeNull();
    expect(matchMath("$ x$")).toBeNull();
    expect(matchMath("$x\ny$")).toBeNull();
    expect(matchMath("\\(see below\\)")).toBeNull();
  });
});

describe("markdown math", () => {
  it("renders inline and display math as text spans", () => {
    const out = html("posts ($\\ge 5$ prior reposts, age $0.1\\text{–}48\\text{ h}$) **1-to-1**");
    expect(out).toContain('<span class="md-math" title="\\ge 5">≥ 5</span>');
    expect(out).toContain(">0.1–48 h</span>");
    expect(out).toContain("<strong>1-to-1</strong>");
    expect(html("$$\n\\frac{a}{b}\n$$")).toContain('<span class="md-math md-math-display" title="\\frac{a}{b}">a/b</span>');
  });

  it("keeps code spans, escapes and prices literal", () => {
    expect(html("`$x^2$`")).toContain("<code>$x^2$</code>");
    expect(html("\\$x^2$")).not.toContain("md-math");
    expect(html("costs $5 and $10")).toContain("costs $5 and $10");
  });
});
