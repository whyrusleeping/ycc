import Foundation

/// Inline TeX in model text (`$\ge 5$`, `\(x^2\)`, `$$\frac{a}{b}$$`) shown as
/// Unicode text. Agents reach for TeX notation in prose; a typesetting engine
/// would not fit inside SwiftUI `Text`, while what they actually write —
/// relations, Greek letters, sub/superscripts, `\text`, simple fractions —
/// reads fine as plain Unicode ("≥ 5", "0.1–48 h", "xⁿ⁺¹", "(a+b)/c").
/// Unknown commands stay visible as written.
///
/// Keep in step with clients/web/src/features/markdown/math.ts: both clients
/// run the same delimiter rules and conversion, pinned by the same test
/// vectors (InlineMathTests.swift, clients/web/test/math.test.tsx).
public enum InlineMath {
    public struct Span: Equatable, Sendable {
        /// Characters consumed, delimiters included.
        public let length: Int
        /// The TeX between the delimiters.
        public let tex: String
        /// `$$…$$` or `\[…\]`.
        public let display: Bool
    }

    /// Replace the math spans in one block of inline markdown with their
    /// Unicode text, escaped so the markdown parser shows it literally. Code
    /// spans and backslash escapes are left untouched.
    public static func rewriteMarkdown(_ markdown: String) -> String {
        guard markdown.contains("$") || markdown.contains("\\(") || markdown.contains("\\[") else {
            return markdown
        }
        let chars = Array(markdown)
        var out = ""
        var index = 0
        while index < chars.count {
            let c = chars[index]
            if c == "`" {
                var run = 0
                while index + run < chars.count, chars[index + run] == "`" { run += 1 }
                if let end = closingBackticks(chars, from: index + run, run: run) {
                    out += String(chars[index..<end])
                    index = end
                } else {
                    out += String(repeating: "`", count: run)
                    index += run
                }
                continue
            }
            if c == "$" || (c == "\\" && index + 1 < chars.count && (chars[index + 1] == "(" || chars[index + 1] == "[")) {
                let prev: Character? = index > 0 ? chars[index - 1] : nil
                if let span = match(chars, at: index, prev: prev) {
                    out += escaped(toUnicode(span.tex))
                    index += span.length
                    continue
                }
            }
            if c == "\\", index + 1 < chars.count {
                out.append(c)
                out.append(chars[index + 1])
                index += 2
                continue
            }
            out.append(c)
            index += 1
        }
        return out
    }

    private static func closingBackticks(_ chars: [Character], from start: Int, run: Int) -> Int? {
        var index = start
        while index < chars.count {
            guard chars[index] == "`" else { index += 1; continue }
            var length = 0
            while index + length < chars.count, chars[index + length] == "`" { length += 1 }
            if length == run { return index + length }
            index += length
        }
        return nil
    }

    /// Backslash-escape ASCII punctuation (CommonMark allows it for all of
    /// them) so converted math never reads as emphasis, links or code.
    private static func escaped(_ text: String) -> String {
        var out = ""
        for c in text {
            if c.isASCII, c.isPunctuation || c.isSymbol { out.append("\\") }
            out.append(c)
        }
        return out
    }

    /// The math span starting at `start`, or nil. `prev` is the character
    /// before it (a `$` glued to a word, as in `US$5`, never opens math).
    ///
    /// Delimiters follow pandoc's rules so currency survives: `$…$` must not
    /// open before whitespace or close after it, the closing `$` may not be
    /// followed by a digit, and neither may span a line. `$…$` and `\(…\)`
    /// must also look like math (a TeX command, `^`, `_`, `=`, `<`, `>`,
    /// braces, or a lone variable); `$…$` content with a four-letter word
    /// (`$HOME_DIR/$`) is taken as text.
    public static func match(_ text: String, prev: Character? = nil) -> Span? {
        match(Array(text), at: 0, prev: prev)
    }

    static func match(_ chars: [Character], at start: Int, prev: Character?) -> Span? {
        func at(_ i: Int) -> Character? { i < chars.count ? chars[i] : nil }
        func find(_ a: Character, _ b: Character, from: Int) -> Int? {
            var i = from
            while i + 1 < chars.count {
                if chars[i] == a, chars[i + 1] == b { return i }
                i += 1
            }
            return nil
        }
        func hasBlankLine(_ s: String) -> Bool {
            s.range(of: #"\n[ \t]*\n"#, options: .regularExpression) != nil
        }

        if at(start) == "$", at(start + 1) == "$" {
            guard let end = find("$", "$", from: start + 2) else { return nil }
            let tex = String(chars[(start + 2)..<end])
            if tex.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty || hasBlankLine(tex) { return nil }
            return Span(length: end + 2 - start, tex: tex, display: true)
        }
        if at(start) == "$" {
            if let prev, isAlnum(prev) { return nil }
            guard let next = at(start + 1), !isSpace(next) else { return nil }
            var i = start + 1
            while i < chars.count {
                let c = chars[i]
                if c == "\\" { i += 2; continue }
                if c == "\n" { return nil }
                let digitAfter = at(i + 1).map { $0.isASCII && $0.isNumber } ?? false
                if c == "$", !isSpace(chars[i - 1]), !digitAfter {
                    let tex = String(chars[(start + 1)..<i])
                    return looksLikeMath(tex, strict: true)
                        ? Span(length: i + 1 - start, tex: tex, display: false) : nil
                }
                i += 1
            }
            return nil
        }
        if at(start) == "\\", let open = at(start + 1), open == "(" || open == "[" {
            let display = open == "["
            guard let end = find("\\", display ? "]" : ")", from: start + 2) else { return nil }
            let tex = String(chars[(start + 2)..<end])
            if hasBlankLine(tex) || !looksLikeMath(tex, strict: false) { return nil }
            return Span(length: end + 2 - start, tex: tex, display: display)
        }
        return nil
    }

    private static func looksLikeMath(_ tex: String, strict: Bool) -> Bool {
        let t = tex.trimmingCharacters(in: .whitespacesAndNewlines)
        if t.isEmpty { return false }
        if t.range(of: #"\\[A-Za-z]"#, options: .regularExpression) != nil { return true }
        if t.range(of: #"^[A-Za-z][A-Za-z0-9]?$"#, options: .regularExpression) != nil { return true }
        if t.range(of: #"[=<>^_{}]"#, options: .regularExpression) == nil { return false }
        return !strict || t.range(of: #"[A-Za-z]{4,}"#, options: .regularExpression) == nil
    }

    static func isSpace(_ c: Character) -> Bool { c == " " || c == "\t" || c == "\n" || c == "\r" || c == "\r\n" }
    static func isAlnum(_ c: Character) -> Bool { c.isLetter || c.isNumber }
    static func isASCIILetter(_ c: Character) -> Bool { c.isASCII && c.isLetter }

    /// Convert TeX math to readable Unicode text.
    public static func toUnicode(_ tex: String) -> String {
        var reader = Reader(s: Array(tex))
        var out = reader.sequence(inGroup: false)
        out = out.replacingOccurrences(of: #"[ \t\r\n]+"#, with: " ", options: .regularExpression)
        out = out.replacingOccurrences(of: " ?\u{2028} ?", with: "\n", options: .regularExpression)
        out = out.replacingOccurrences(of: #"([(\[{⟨]) "#, with: "$1", options: .regularExpression)
        out = out.replacingOccurrences(of: #" ([)\]}⟩,;])"#, with: "$1", options: .regularExpression)
        return out.trimmingCharacters(in: .whitespaces)
    }

    enum Kind { case ord, rel, bin, fn }

    struct Reader {
        let s: [Character]
        var i = 0

        var peek: Character? { i < s.count ? s[i] : nil }

        mutating func sequence(inGroup: Bool) -> String {
            var out = ""
            while let c = peek {
                if c == "}" {
                    i += 1
                    if inGroup { return out }
                    continue
                }
                if c == "{" {
                    i += 1
                    out += sequence(inGroup: true)
                } else if c == "\\" {
                    let (text, kind) = command()
                    out += spaced(text, kind, before: out)
                } else if c == "^" || c == "_" {
                    i += 1
                    out += InlineMath.script(argument(), c)
                } else {
                    i += 1
                    out += plain[c] ?? String(c)
                }
            }
            return out
        }

        /// TeX-like spacing: relations get spaces, binary operators too unless unary or last.
        func spaced(_ text: String, _ kind: Kind, before: String) -> String {
            let last = before.reversed().first(where: { !InlineMath.isSpace($0) })
            switch kind {
            case .rel:
                return " \(text) "
            case .bin:
                guard let last, !"([{⟨=<>".contains(last), !relations.contains(String(last)),
                      let next = peek, next != "}" else { return text }
                return " \(text) "
            case .fn:
                let lead = before.last.map(InlineMath.isAlnum) == true ? " " : ""
                let trail = peek.map { InlineMath.isAlnum($0) || $0 == "\\" } == true ? " " : ""
                return lead + text + trail
            case .ord:
                return text
            }
        }

        mutating func skipSpaces() {
            while let c = peek, InlineMath.isSpace(c) { i += 1 }
        }

        /// One argument: a braced group, a command, or a single character.
        mutating func argument() -> String {
            skipSpaces()
            guard let c = peek else { return "" }
            if c == "{" {
                i += 1
                return sequence(inGroup: true)
            }
            if c == "\\" { return command().0 }
            i += 1
            return plain[c] ?? String(c)
        }

        /// A text-mode argument (`\text{ h}`): kept as written, escapes resolved.
        mutating func textArgument() -> String {
            skipSpaces()
            guard let first = peek else { return "" }
            guard first == "{" else {
                i += 1
                return String(first)
            }
            i += 1
            var depth = 1
            var out = ""
            while let c = peek {
                i += 1
                if c == "\\", let n = peek {
                    i += 1
                    out += n == "\\" ? "\u{2028}" : String(n)
                    continue
                }
                if c == "{" {
                    depth += 1
                } else if c == "}" {
                    depth -= 1
                    if depth == 0 { break }
                } else {
                    out += c == "~" ? "\u{00a0}" : String(c)
                }
            }
            return out.replacingOccurrences(of: "---", with: "—").replacingOccurrences(of: "--", with: "–")
        }

        mutating func command() -> (String, Kind) {
            i += 1 // the backslash
            guard let first = peek else { return ("\\", .ord) }
            guard InlineMath.isASCIILetter(first) else {
                i += 1
                return (escapes[first] ?? String(first), .ord)
            }
            var name = ""
            while let c = peek, InlineMath.isASCIILetter(c) {
                name.append(c)
                i += 1
            }
            // Plain symbols keep the author's spacing (`\Delta = 1`); everything
            // else swallows it like TeX and spaces itself.
            if let symbol = symbols[name] { return (symbol, .ord) }
            skipSpaces()

            if let symbol = relationSymbols[name] { return (symbol, .rel) }
            if let symbol = binarySymbols[name] { return (symbol, .bin) }
            if functions.contains(name) { return (name, .fn) }
            if textCommands.contains(name) { return (textArgument(), .ord) }
            if styleCommands.contains(name) { return (argument(), .ord) }
            if sizing.contains(name) {
                if peek == "." { i += 1 }
                return ("", .ord)
            }
            if let (mark, perChar) = accents[name] {
                let arg = argument()
                return (perChar ? arg.map { String($0) + mark }.joined() : arg + mark, .ord)
            }
            switch name {
            case "mathbb":
                return (argument().map(InlineMath.doubleStruck).joined(), .ord)
            case "frac", "dfrac", "tfrac", "cfrac":
                let numerator = argument()
                return (InlineMath.fraction(numerator, argument()), .ord)
            case "binom":
                let n = argument()
                return ("(\(n) choose \(argument()))", .ord)
            case "sqrt":
                var index = ""
                if peek == "[" {
                    i += 1
                    var raw = ""
                    while let c = peek, c != "]" {
                        raw.append(c)
                        i += 1
                    }
                    i += 1
                    index = InlineMath.toUnicode(raw)
                }
                let body = argument()
                let root = index == "3" ? "∛" : index == "4" ? "∜" : index.isEmpty ? "√" : InlineMath.script(index, "^") + "√"
                return (root + (InlineMath.isAtom(body) ? body : "(\(body))"), .ord)
            case "not":
                let target = argument().trimmingCharacters(in: .whitespaces)
                return (negated[target] ?? target + "\u{0338}", .rel)
            case "pmod":
                return (" (mod \(argument()))", .ord)
            case "begin", "end", "label", "tag":
                _ = textArgument()
                return ("", .ord)
            case "hspace", "vspace":
                _ = textArgument()
                return (" ", .ord)
            default:
                break
            }
            // Unknown command: keep a following group's content, or show it as written.
            if peek == "{" { return (argument(), .ord) }
            return ("\\" + name + " ", .ord)
        }
    }

    static func isAtom(_ s: String) -> Bool {
        s.count == 1 || (!s.isEmpty && s.allSatisfy { $0.isLetter || $0.isNumber || $0 == "." || $0 == "′" })
    }

    static func fraction(_ numerator: String, _ denominator: String) -> String {
        let n = numerator.trimmingCharacters(in: .whitespaces)
        let d = denominator.trimmingCharacters(in: .whitespaces)
        if let vulgar = vulgarFractions["\(n)/\(d)"] { return vulgar }
        return "\(isAtom(n) ? n : "(\(n))")/\(isAtom(d) ? d : "(\(d))")"
    }

    /// Superscript or subscript: Unicode script characters when every
    /// character has one and at most one is a letter (script letters come
    /// from mixed Unicode blocks and look ragged side by side), else
    /// `x_pairs` / `e^(−λt)`.
    static func script(_ arg: String, _ kind: Character) -> String {
        let s = arg.filter { !isSpace($0) }
        if s.isEmpty { return "" }
        if kind == "^", s == "∘" { return "°" }
        if s.allSatisfy({ $0 == "′" }) { return s }
        let table = kind == "^" ? superscripts : subscripts
        if s.filter(\.isLetter).count <= 1, s.allSatisfy({ table[$0] != nil }) {
            return s.map { table[$0]! }.joined()
        }
        return s.allSatisfy(isAlnum) ? "\(kind)\(s)" : "\(kind)(\(arg.trimmingCharacters(in: .whitespaces)))"
    }

    static func doubleStruck(_ c: Character) -> String {
        if let special = doubleStruckSpecial[c] { return special }
        guard c.isASCII, let ascii = c.asciiValue else { return String(c) }
        let base: UInt32
        switch c {
        case "A"..."Z": base = 0x1D538 + UInt32(ascii - 65)
        case "a"..."z": base = 0x1D552 + UInt32(ascii - 97)
        case "0"..."9": base = 0x1D7D8 + UInt32(ascii - 48)
        default: return String(c)
        }
        return Unicode.Scalar(base).map { String(Character($0)) } ?? String(c)
    }
}

private let plain: [Character: String] = ["~": "\u{00a0}", "&": " ", "-": "−", "'": "′", "*": "∗"]

private let doubleStruckSpecial: [Character: String] = [
    "C": "ℂ", "H": "ℍ", "N": "ℕ", "P": "ℙ", "Q": "ℚ", "R": "ℝ", "Z": "ℤ",
]

private let vulgarFractions: [String: String] = [
    "1/2": "½", "1/3": "⅓", "2/3": "⅔", "1/4": "¼", "3/4": "¾", "1/5": "⅕", "1/8": "⅛",
]

private let escapes: [Character: String] = [
    ",": "\u{2009}", ";": " ", ":": " ", ">": " ", "!": "", " ": " ", "\\": "\u{2028}", "|": "‖",
]

private let relationSymbols: [String: String] = [
    "le": "≤", "leq": "≤", "ge": "≥", "geq": "≥", "leqslant": "⩽", "geqslant": "⩾", "ne": "≠", "neq": "≠",
    "approx": "≈", "sim": "∼", "simeq": "≃", "cong": "≅", "equiv": "≡", "propto": "∝", "ll": "≪", "gg": "≫",
    "lesssim": "≲", "gtrsim": "≳", "prec": "≺", "succ": "≻", "preceq": "⪯", "succeq": "⪰", "asymp": "≍",
    "in": "∈", "notin": "∉", "ni": "∋", "subset": "⊂", "subseteq": "⊆", "supset": "⊃", "supseteq": "⊇",
    "mid": "∣", "nmid": "∤", "parallel": "∥", "perp": "⊥", "models": "⊨", "vdash": "⊢", "doteq": "≐",
    "triangleq": "≜", "coloneqq": "≔", "approxeq": "≊", "nleq": "≰", "ngeq": "≱",
    "to": "→", "rightarrow": "→", "gets": "←", "leftarrow": "←", "Rightarrow": "⇒", "Leftarrow": "⇐",
    "leftrightarrow": "↔", "Leftrightarrow": "⇔", "implies": "⟹", "impliedby": "⟸", "iff": "⟺",
    "mapsto": "↦", "longrightarrow": "⟶", "longleftarrow": "⟵", "Longrightarrow": "⟹",
    "longmapsto": "⟼", "hookrightarrow": "↪", "leadsto": "⇝", "rightleftharpoons": "⇌",
    "uparrow": "↑", "downarrow": "↓", "Uparrow": "⇑", "Downarrow": "⇓",
    "nearrow": "↗", "searrow": "↘", "swarrow": "↙", "nwarrow": "↖",
]
private let relations = Set(relationSymbols.values)

private let binarySymbols: [String: String] = [
    "times": "×", "cdot": "·", "div": "÷", "pm": "±", "mp": "∓", "ast": "∗", "star": "⋆", "bullet": "•",
    "oplus": "⊕", "otimes": "⊗", "ominus": "⊖", "odot": "⊙", "cup": "∪", "cap": "∩", "setminus": "∖",
    "wedge": "∧", "land": "∧", "vee": "∨", "lor": "∨", "sqcup": "⊔", "sqcap": "⊓", "uplus": "⊎",
    "diamond": "⋄", "wr": "≀", "bmod": "mod", "mod": "mod",
]

private let symbols: [String: String] = [
    "alpha": "α", "beta": "β", "gamma": "γ", "delta": "δ", "epsilon": "ε", "varepsilon": "ε", "zeta": "ζ",
    "eta": "η", "theta": "θ", "vartheta": "ϑ", "iota": "ι", "kappa": "κ", "lambda": "λ", "mu": "μ", "nu": "ν",
    "xi": "ξ", "omicron": "ο", "pi": "π", "varpi": "ϖ", "rho": "ρ", "varrho": "ϱ", "sigma": "σ",
    "varsigma": "ς", "tau": "τ", "upsilon": "υ", "phi": "φ", "varphi": "φ", "chi": "χ", "psi": "ψ",
    "omega": "ω", "Gamma": "Γ", "Delta": "Δ", "Theta": "Θ", "Lambda": "Λ", "Xi": "Ξ", "Pi": "Π",
    "Sigma": "Σ", "Upsilon": "Υ", "Phi": "Φ", "Psi": "Ψ", "Omega": "Ω",
    "infty": "∞", "partial": "∂", "nabla": "∇", "forall": "∀", "exists": "∃", "nexists": "∄", "neg": "¬",
    "lnot": "¬", "emptyset": "∅", "varnothing": "∅", "ell": "ℓ", "hbar": "ℏ", "Re": "ℜ", "Im": "ℑ",
    "aleph": "ℵ", "wp": "℘", "prime": "′", "circ": "∘", "degree": "°", "angle": "∠", "triangle": "△",
    "Box": "□", "square": "□", "blacksquare": "■", "ldots": "…", "dots": "…", "dotsc": "…", "dotso": "…",
    "cdots": "⋯", "dotsb": "⋯", "vdots": "⋮", "ddots": "⋱", "langle": "⟨", "rangle": "⟩", "lceil": "⌈",
    "rceil": "⌉", "lfloor": "⌊", "rfloor": "⌋", "vert": "|", "lvert": "|", "rvert": "|", "Vert": "‖",
    "lVert": "‖", "rVert": "‖", "lbrace": "{", "rbrace": "}", "lbrack": "[", "rbrack": "]",
    "backslash": "\\", "therefore": "∴", "because": "∵", "top": "⊤", "bot": "⊥", "sum": "∑", "prod": "∏",
    "coprod": "∐", "int": "∫", "iint": "∬", "iiint": "∭", "oint": "∮", "bigcup": "⋃", "bigcap": "⋂",
    "bigoplus": "⨁", "bigotimes": "⨂", "checkmark": "✓", "dagger": "†", "ddagger": "‡", "S": "§",
    "P": "¶", "sharp": "♯", "flat": "♭", "natural": "♮", "complement": "∁", "colon": ":",
    "quad": "\u{2003}", "qquad": "\u{2003}\u{2003}", "textendash": "–", "textemdash": "—",
    "textdegree": "°", "euro": "€", "pounds": "£", "copyright": "©",
]

private let functions: Set<String> = [
    "log", "ln", "lg", "exp", "sin", "cos", "tan", "cot", "sec", "csc", "sinh", "cosh", "tanh",
    "arcsin", "arccos", "arctan", "max", "min", "sup", "inf", "lim", "liminf", "limsup", "arg",
    "argmax", "argmin", "det", "dim", "ker", "deg", "gcd", "lcm", "Pr", "hom",
]

private let textCommands: Set<String> = [
    "text", "textrm", "textnormal", "textit", "textbf", "textsf", "texttt", "textup", "mbox", "hbox", "emph",
]

private let styleCommands: Set<String> = [
    "mathrm", "mathbf", "mathit", "mathsf", "mathtt", "mathcal", "mathscr", "mathfrak",
    "boldsymbol", "bm", "operatorname", "boxed",
]

private let sizing: Set<String> = [
    "left", "right", "middle", "big", "Big", "bigg", "Bigg", "bigl", "bigr", "Bigl", "Bigr",
    "biggl", "biggr", "Biggl", "Biggr", "displaystyle", "textstyle", "scriptstyle", "limits",
    "nolimits", "nonumber", "notag",
]

/// Combining mark, and whether it goes on every character (bars) or once.
private let accents: [String: (String, Bool)] = [
    "hat": ("\u{0302}", false), "widehat": ("\u{0302}", false), "tilde": ("\u{0303}", false),
    "widetilde": ("\u{0303}", false), "bar": ("\u{0304}", true), "overline": ("\u{0305}", true),
    "underline": ("\u{0332}", true), "vec": ("\u{20D7}", false), "dot": ("\u{0307}", false),
    "ddot": ("\u{0308}", false), "acute": ("\u{0301}", false), "grave": ("\u{0300}", false),
    "check": ("\u{030C}", false), "breve": ("\u{0306}", false),
]

private let negated: [String: String] = [
    "=": "≠", "∈": "∉", "<": "≮", ">": "≯", "≤": "≰", "≥": "≱", "⊂": "⊄", "⊆": "⊈", "≡": "≢",
    "∼": "≁", "≈": "≉", "∣": "∤",
]

private let superscripts: [Character: String] = [
    "0": "⁰", "1": "¹", "2": "²", "3": "³", "4": "⁴", "5": "⁵", "6": "⁶", "7": "⁷", "8": "⁸",
    "9": "⁹", "+": "⁺", "-": "⁻", "−": "⁻", "=": "⁼", "(": "⁽", ")": "⁾",
    "a": "ᵃ", "b": "ᵇ", "c": "ᶜ", "d": "ᵈ", "e": "ᵉ", "f": "ᶠ", "g": "ᵍ", "h": "ʰ", "i": "ⁱ", "j": "ʲ", "k": "ᵏ",
    "l": "ˡ", "m": "ᵐ", "n": "ⁿ", "o": "ᵒ", "p": "ᵖ", "r": "ʳ", "s": "ˢ", "t": "ᵗ", "u": "ᵘ", "v": "ᵛ", "w": "ʷ",
    "x": "ˣ", "y": "ʸ", "z": "ᶻ", "A": "ᴬ", "B": "ᴮ", "D": "ᴰ", "E": "ᴱ", "G": "ᴳ", "H": "ᴴ", "I": "ᴵ", "J": "ᴶ",
    "K": "ᴷ", "L": "ᴸ", "M": "ᴹ", "N": "ᴺ", "O": "ᴼ", "P": "ᴾ", "R": "ᴿ", "T": "ᵀ", "U": "ᵁ", "V": "ⱽ", "W": "ᵂ",
    "β": "ᵝ", "γ": "ᵞ", "δ": "ᵟ", "θ": "ᶿ", "φ": "ᵠ", "χ": "ᵡ",
]

private let subscripts: [Character: String] = [
    "0": "₀", "1": "₁", "2": "₂", "3": "₃", "4": "₄", "5": "₅", "6": "₆", "7": "₇", "8": "₈",
    "9": "₉", "+": "₊", "-": "₋", "−": "₋", "=": "₌", "(": "₍", ")": "₎",
    "a": "ₐ", "e": "ₑ", "h": "ₕ", "i": "ᵢ", "j": "ⱼ", "k": "ₖ", "l": "ₗ", "m": "ₘ", "n": "ₙ", "o": "ₒ", "p": "ₚ",
    "r": "ᵣ", "s": "ₛ", "t": "ₜ", "u": "ᵤ", "v": "ᵥ", "x": "ₓ", "β": "ᵦ", "γ": "ᵧ", "ρ": "ᵨ", "φ": "ᵩ",
    "χ": "ᵪ",
]
