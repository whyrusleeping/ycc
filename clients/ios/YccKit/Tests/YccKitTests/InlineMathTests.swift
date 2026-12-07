import XCTest
@testable import YccKit

/// TeX math in model text renders as Unicode. The conversion vectors mirror
/// clients/web/test/math.test.tsx so both clients show the same text.
final class InlineMathTests: XCTestCase {
    func testConversionVectors() {
        let vectors: [(String, String)] = [
            (#"\ge 5"#, "≥ 5"),
            (#"0.1\text{–}48\text{ h}"#, "0.1–48 h"),
            ("p < 0.05", "p < 0.05"),
            ("x^2 + y_{i}", "x² + yᵢ"),
            ("x^{n+1}", "xⁿ⁺¹"),
            (#"e^{-\lambda t}"#, "e^(−λ t)"),
            ("x_{t-1}", "xₜ₋₁"),
            (#"\frac{a+b}{c}"#, "(a+b)/c"),
            (#"\frac12"#, "½"),
            (#"\sqrt{2}"#, "√2"),
            (#"\sqrt{x + 1}"#, "√(x + 1)"),
            (#"\alpha\beta \Delta"#, "αβ Δ"),
            (#"\Delta = 0.42"#, "Δ = 0.42"),
            ("x_{ij}", "x_ij"),
            (#"a\cdot b"#, "a · b"),
            (#"\pm 0.3"#, "±0.3"),
            (#"3\times"#, "3×"),
            (#"x\to\infty"#, "x → ∞"),
            (#"90^\circ"#, "90°"),
            (#"\mathbb{R}^n"#, "ℝⁿ"),
            (#"\log n"#, "log n"),
            (#"\max_i"#, "maxᵢ"),
            (#"\left( a \right)"#, "(a)"),
            (#"\hat{\beta}"#, "β̂"),
            (#"\not= 0"#, "≠ 0"),
            (#"\sum_{i=1}^{n} x_i"#, "∑ᵢ₌₁ⁿ xᵢ"),
            (#"p_{\text{Bluesky}}"#, "p_Bluesky"),
            (#"50\%"#, "50%"),
            (#"\unknown x"#, #"\unknown x"#),
            (#"\textsc{abc}"#, "abc"),
        ]
        for (tex, want) in vectors {
            XCTAssertEqual(InlineMath.toUnicode(tex), want, tex)
        }
    }

    func testDelimiters() {
        XCTAssertEqual(InlineMath.match(#"$\ge 5$ prior"#), .init(length: 7, tex: #"\ge 5"#, display: false))
        XCTAssertEqual(InlineMath.match("$n$ items")?.tex, "n")
        XCTAssertEqual(InlineMath.match("$$\n\\frac{a}{b}\n$$")?.display, true)
        XCTAssertEqual(InlineMath.match(#"\(x^2\) and"#)?.length, 7)
        XCTAssertEqual(InlineMath.match(#"\[x = 1\]"#)?.display, true)
    }

    func testCurrencyShellVariablesAndEscapedParenthesesStayText() {
        XCTAssertNil(InlineMath.match("$5 and $10"))
        XCTAssertNil(InlineMath.match("$5/$6"))
        XCTAssertNil(InlineMath.match("$HOME_DIR/$USER"))
        XCTAssertNil(InlineMath.match("$PATH and $HOME"))
        XCTAssertNil(InlineMath.match("$x$", prev: "S"))
        XCTAssertNil(InlineMath.match("$ x$"))
        XCTAssertNil(InlineMath.match("$x\ny$"))
        XCTAssertNil(InlineMath.match(#"\(see below\)"#))
    }

    func testRewriteEscapesMathAndKeepsCodeSpansAndEscapes() {
        XCTAssertEqual(
            InlineMath.rewriteMarkdown(#"posts ($\ge 5$ prior, age $0.1\text{–}48\text{ h}$) **1-to-1**"#),
            #"posts (≥ 5 prior, age 0\.1–48 h) **1-to-1**"#)
        XCTAssertEqual(InlineMath.rewriteMarkdown(#"$a*b^2$ and $x_1$"#), #"a∗b² and x₁"#)
        XCTAssertEqual(InlineMath.rewriteMarkdown(#"$\frac{a+b}{2}$"#), #"\(a\+b\)\/2"#)
        XCTAssertEqual(InlineMath.rewriteMarkdown("`$x^2$` and ``a `$y^2$` b``"), "`$x^2$` and ``a `$y^2$` b``")
        XCTAssertEqual(InlineMath.rewriteMarkdown(#"\$x^2$"#), #"\$x^2$"#)
        XCTAssertEqual(InlineMath.rewriteMarkdown("costs $5 and $10"), "costs $5 and $10")
    }

    #if canImport(Darwin)
    func testRewrittenMarkdownParsesToTheConvertedText() throws {
        var options = AttributedString.MarkdownParsingOptions()
        options.interpretedSyntax = .inlineOnlyPreservingWhitespace
        let parsed = try AttributedString(
            markdown: InlineMath.rewriteMarkdown(#"age $\frac{a+b}{2} \le 48\text{ h}$ **ok**"#), options: options)
        XCTAssertEqual(String(parsed.characters), "age (a+b)/2 ≤ 48 h ok")
    }
    #endif
}
