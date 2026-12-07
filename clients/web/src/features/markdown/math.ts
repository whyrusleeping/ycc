// Inline TeX in model text ($\ge 5$, \(x^2\), $$\frac{a}{b}$$) shown as
// Unicode text. Agents reach for TeX notation in prose; a typesetting engine
// would mean fonts plus injected HTML, while what they actually write —
// relations, Greek letters, sub/superscripts, \text, simple fractions — reads
// fine as plain Unicode ("≥ 5", "0.1–48 h", "xⁿ⁺¹", "(a+b)/c"). Unknown
// commands stay visible as written.
//
// Keep in step with clients/ios/YccKit/Sources/YccKit/InlineMath.swift: both
// clients run the same delimiter rules and conversion, pinned by the same
// test vectors (test/math.test.ts, InlineMathTests.swift).

export interface MathSpan {
  /** The source text including delimiters. */
  raw: string;
  /** The TeX between the delimiters. */
  tex: string;
  /** `$$…$$` or `\[…\]`. */
  display: boolean;
}

const isSpace = (c: string | undefined) => c === " " || c === "\t" || c === "\n" || c === "\r";
const isDigit = (c: string | undefined) => c !== undefined && c >= "0" && c <= "9";
const isAlnum = (c: string | undefined) => c !== undefined && /^[\p{L}\p{N}]$/u.test(c);

/**
 * The math span at the very start of `src`, or null. `prev` is the character
 * before it (a `$` glued to a word, as in `US$5`, never opens math).
 *
 * Delimiters follow pandoc's rules so currency survives: `$…$` must not open
 * before whitespace or close after it, the closing `$` may not be followed by
 * a digit, and neither may span a line. `$…$` and `\(…\)` must also look like
 * math (a TeX command, `^`, `_`, `=`, `<`, `>`, braces, or a lone variable);
 * `$…$` content with a four-letter word (`$HOME_DIR/$`) is taken as text.
 */
export function matchMath(src: string, prev = ""): MathSpan | null {
  if (src.startsWith("$$")) {
    const end = src.indexOf("$$", 2);
    if (end < 0) return null;
    const tex = src.slice(2, end);
    if (!tex.trim() || /\n[ \t]*\n/.test(tex)) return null;
    return { raw: src.slice(0, end + 2), tex, display: true };
  }
  if (src.startsWith("$")) {
    if (isAlnum(prev) || isSpace(src[1]) || src[1] === undefined) return null;
    for (let i = 1; i < src.length; i++) {
      const c = src[i];
      if (c === "\\") {
        i++;
        continue;
      }
      if (c === "\n") return null;
      if (c === "$" && !isSpace(src[i - 1]) && !isDigit(src[i + 1])) {
        const tex = src.slice(1, i);
        return looksLikeMath(tex, true) ? { raw: src.slice(0, i + 1), tex, display: false } : null;
      }
    }
    return null;
  }
  if (src.startsWith("\\(") || src.startsWith("\\[")) {
    const display = src[1] === "[";
    const end = src.indexOf(display ? "\\]" : "\\)", 2);
    if (end < 0) return null;
    const tex = src.slice(2, end);
    if (/\n[ \t]*\n/.test(tex) || !looksLikeMath(tex, false)) return null;
    return { raw: src.slice(0, end + 2), tex, display };
  }
  return null;
}

function looksLikeMath(tex: string, strict: boolean): boolean {
  const t = tex.trim();
  if (!t) return false;
  if (/\\[A-Za-z]/.test(t)) return true;
  if (/^[A-Za-z][A-Za-z0-9]?$/.test(t)) return true;
  if (!/[=<>^_{}]/.test(t)) return false;
  return !strict || !/[A-Za-z]{4,}/.test(t);
}

/** Convert TeX math to readable Unicode text. */
export function texToUnicode(tex: string): string {
  const r: Reader = { s: Array.from(tex), i: 0 };
  return seq(r, false)
    .replace(/[ \t\r\n]+/g, " ")
    .replace(/ ?\u2028 ?/g, "\n")
    .replace(/([([{⟨]) /g, "$1")
    .replace(/ ([)\]}⟩,;])/g, "$1")
    .trim();
}

interface Reader {
  s: string[];
  i: number;
}

type Kind = "ord" | "rel" | "bin" | "fn";

function seq(r: Reader, inGroup: boolean): string {
  let out = "";
  while (r.i < r.s.length) {
    const c = r.s[r.i]!;
    if (c === "}") {
      r.i++;
      if (inGroup) return out;
      continue;
    }
    if (c === "{") {
      r.i++;
      out += seq(r, true);
    } else if (c === "\\") {
      const [text, kind] = command(r);
      out += spaced(text, kind, out, r);
    } else if (c === "^" || c === "_") {
      r.i++;
      out += script(argument(r), c);
    } else {
      r.i++;
      out += PLAIN[c] ?? c;
    }
  }
  return out;
}

const PLAIN: Record<string, string> = { "~": "\u00a0", "&": " ", "-": "−", "'": "′", "*": "∗" };

/** TeX-like spacing: relations get spaces, binary operators too unless unary or last. */
function spaced(text: string, kind: Kind, before: string, r: Reader): string {
  const last = before.trimEnd().slice(-1);
  const next = r.s[r.i];
  switch (kind) {
    case "rel":
      return ` ${text} `;
    case "bin":
      if (!last || "([{⟨=<>".includes(last) || RELATIONS.has(last) || next === undefined || next === "}") return text;
      return ` ${text} `;
    case "fn": {
      const lead = isAlnum(before.slice(-1)) ? " " : "";
      const trail = next !== undefined && (isAlnum(next) || next === "\\") ? " " : "";
      return lead + text + trail;
    }
    default:
      return text;
  }
}

function skipSpaces(r: Reader) {
  while (isSpace(r.s[r.i])) r.i++;
}

/** One argument: a braced group, a command, or a single character. */
function argument(r: Reader): string {
  skipSpaces(r);
  const c = r.s[r.i];
  if (c === undefined) return "";
  if (c === "{") {
    r.i++;
    return seq(r, true);
  }
  if (c === "\\") return command(r)[0];
  r.i++;
  return PLAIN[c] ?? c;
}

/** A text-mode argument (`\text{ h}`): kept as written, escapes resolved. */
function textArgument(r: Reader): string {
  skipSpaces(r);
  if (r.s[r.i] !== "{") return r.i < r.s.length ? r.s[r.i++]! : "";
  r.i++;
  let depth = 1;
  let out = "";
  while (r.i < r.s.length) {
    const c = r.s[r.i++]!;
    if (c === "\\" && r.i < r.s.length) {
      const n = r.s[r.i++]!;
      out += n === "\\" ? "\u2028" : n;
      continue;
    }
    if (c === "{") depth++;
    else if (c === "}" && --depth === 0) break;
    else out += c === "~" ? "\u00a0" : c;
  }
  return out.replace(/---/g, "—").replace(/--/g, "–");
}

function command(r: Reader): [string, Kind] {
  r.i++; // the backslash
  const first = r.s[r.i];
  if (first === undefined) return ["\\", "ord"];
  if (!/[A-Za-z]/.test(first)) {
    r.i++;
    return [ESCAPES[first] ?? first, "ord"];
  }
  let name = "";
  while (r.i < r.s.length && /[A-Za-z]/.test(r.s[r.i]!)) name += r.s[r.i++];
  // Plain symbols keep the author's spacing (`\Delta = 1`); everything else
  // swallows it like TeX and spaces itself.
  if (name in SYMBOLS) return [SYMBOLS[name]!, "ord"];
  skipSpaces(r);

  if (name in RELATION_SYMBOLS) return [RELATION_SYMBOLS[name]!, "rel"];
  if (name in BINARY_SYMBOLS) return [BINARY_SYMBOLS[name]!, "bin"];
  if (FUNCTIONS.has(name)) return [name, "fn"];
  if (TEXT_COMMANDS.has(name)) return [textArgument(r), "ord"];
  if (STYLE_COMMANDS.has(name)) return [argument(r), "ord"];
  if (SIZING.has(name)) {
    if (r.s[r.i] === ".") r.i++;
    return ["", "ord"];
  }
  if (name in ACCENTS) return [accent(argument(r), ACCENTS[name]!), "ord"];
  switch (name) {
    case "mathbb":
      return [Array.from(argument(r), doubleStruck).join(""), "ord"];
    case "frac":
    case "dfrac":
    case "tfrac":
    case "cfrac": {
      const num = argument(r);
      return [fraction(num, argument(r)), "ord"];
    }
    case "binom": {
      const n = argument(r);
      return [`(${n} choose ${argument(r)})`, "ord"];
    }
    case "sqrt": {
      let index = "";
      if (r.s[r.i] === "[") {
        r.i++;
        let raw = "";
        while (r.i < r.s.length && r.s[r.i] !== "]") raw += r.s[r.i++];
        r.i++;
        index = texToUnicode(raw);
      }
      const body = argument(r);
      const root = index === "3" ? "∛" : index === "4" ? "∜" : index ? script(index, "^") + "√" : "√";
      return [root + (isAtom(body) ? body : `(${body})`), "ord"];
    }
    case "not": {
      const target = argument(r).trim();
      return [NEGATED[target] ?? target + "\u0338", "rel"];
    }
    case "pmod":
      return [` (mod ${argument(r)})`, "ord"];
    case "begin":
    case "end":
    case "label":
    case "tag":
      textArgument(r);
      return ["", "ord"];
    case "hspace":
    case "vspace":
      textArgument(r);
      return [" ", "ord"];
  }
  // Unknown command: keep a following group's content, or show it as written.
  if (r.s[r.i] === "{") return [argument(r), "ord"];
  return ["\\" + name + " ", "ord"];
}

function isAtom(s: string): boolean {
  return /^[\p{L}\p{N}.′]+$/u.test(s) || Array.from(s).length === 1;
}

const VULGAR: Record<string, string> = {
  "1/2": "½", "1/3": "⅓", "2/3": "⅔", "1/4": "¼", "3/4": "¾", "1/5": "⅕", "1/8": "⅛",
};

function fraction(num: string, den: string): string {
  const n = num.trim();
  const d = den.trim();
  return VULGAR[`${n}/${d}`] ?? `${isAtom(n) ? n : `(${n})`}/${isAtom(d) ? d : `(${d})`}`;
}

/**
 * Superscript or subscript: Unicode script characters when every character
 * has one and at most one is a letter (script letters come from mixed Unicode
 * blocks and look ragged side by side), else `x_pairs` / `e^(−λt)`.
 */
function script(arg: string, kind: "^" | "_"): string {
  const s = arg.replace(/[ \t\r\n]+/g, "");
  if (!s) return "";
  if (kind === "^" && s === "∘") return "°";
  if (/^′+$/.test(s)) return s;
  const table = kind === "^" ? SUPERSCRIPTS : SUBSCRIPTS;
  const chars = Array.from(s);
  const letters = chars.filter((c) => /\p{L}/u.test(c)).length;
  if (letters <= 1 && chars.every((c) => c in table)) return chars.map((c) => table[c]).join("");
  return /^[\p{L}\p{N}]+$/u.test(s) ? kind + s : `${kind}(${arg.trim()})`;
}

function accent(arg: string, [mark, perChar]: [string, boolean]): string {
  const chars = Array.from(arg);
  if (perChar) return chars.map((c) => c + mark).join("");
  return arg + mark;
}

function doubleStruck(c: string): string {
  if (c in DOUBLE_STRUCK) return DOUBLE_STRUCK[c]!;
  const code = c.codePointAt(0)!;
  if (c >= "A" && c <= "Z") return String.fromCodePoint(0x1d538 + code - 65);
  if (c >= "a" && c <= "z") return String.fromCodePoint(0x1d552 + code - 97);
  if (c >= "0" && c <= "9") return String.fromCodePoint(0x1d7d8 + code - 48);
  return c;
}

const DOUBLE_STRUCK: Record<string, string> = { C: "ℂ", H: "ℍ", N: "ℕ", P: "ℙ", Q: "ℚ", R: "ℝ", Z: "ℤ" };

const ESCAPES: Record<string, string> = {
  ",": "\u2009", ";": " ", ":": " ", ">": " ", "!": "", " ": " ", "\\": "\u2028", "|": "‖",
};

const RELATION_SYMBOLS: Record<string, string> = {
  le: "≤", leq: "≤", ge: "≥", geq: "≥", leqslant: "⩽", geqslant: "⩾", ne: "≠", neq: "≠",
  approx: "≈", sim: "∼", simeq: "≃", cong: "≅", equiv: "≡", propto: "∝", ll: "≪", gg: "≫",
  lesssim: "≲", gtrsim: "≳", prec: "≺", succ: "≻", preceq: "⪯", succeq: "⪰", asymp: "≍",
  in: "∈", notin: "∉", ni: "∋", subset: "⊂", subseteq: "⊆", supset: "⊃", supseteq: "⊇",
  mid: "∣", nmid: "∤", parallel: "∥", perp: "⊥", models: "⊨", vdash: "⊢", doteq: "≐",
  triangleq: "≜", coloneqq: "≔", approxeq: "≊", nleq: "≰", ngeq: "≱",
  to: "→", rightarrow: "→", gets: "←", leftarrow: "←", Rightarrow: "⇒", Leftarrow: "⇐",
  leftrightarrow: "↔", Leftrightarrow: "⇔", implies: "⟹", impliedby: "⟸", iff: "⟺",
  mapsto: "↦", longrightarrow: "⟶", longleftarrow: "⟵", Longrightarrow: "⟹",
  longmapsto: "⟼", hookrightarrow: "↪", leadsto: "⇝", rightleftharpoons: "⇌",
  uparrow: "↑", downarrow: "↓", Uparrow: "⇑", Downarrow: "⇓",
  nearrow: "↗", searrow: "↘", swarrow: "↙", nwarrow: "↖",
};
const RELATIONS = new Set(Object.values(RELATION_SYMBOLS));

const BINARY_SYMBOLS: Record<string, string> = {
  times: "×", cdot: "·", div: "÷", pm: "±", mp: "∓", ast: "∗", star: "⋆", bullet: "•",
  oplus: "⊕", otimes: "⊗", ominus: "⊖", odot: "⊙", cup: "∪", cap: "∩", setminus: "∖",
  wedge: "∧", land: "∧", vee: "∨", lor: "∨", sqcup: "⊔", sqcap: "⊓", uplus: "⊎",
  diamond: "⋄", wr: "≀", bmod: "mod", mod: "mod",
};

const SYMBOLS: Record<string, string> = {
  alpha: "α", beta: "β", gamma: "γ", delta: "δ", epsilon: "ε", varepsilon: "ε", zeta: "ζ",
  eta: "η", theta: "θ", vartheta: "ϑ", iota: "ι", kappa: "κ", lambda: "λ", mu: "μ", nu: "ν",
  xi: "ξ", omicron: "ο", pi: "π", varpi: "ϖ", rho: "ρ", varrho: "ϱ", sigma: "σ",
  varsigma: "ς", tau: "τ", upsilon: "υ", phi: "φ", varphi: "φ", chi: "χ", psi: "ψ",
  omega: "ω", Gamma: "Γ", Delta: "Δ", Theta: "Θ", Lambda: "Λ", Xi: "Ξ", Pi: "Π",
  Sigma: "Σ", Upsilon: "Υ", Phi: "Φ", Psi: "Ψ", Omega: "Ω",
  infty: "∞", partial: "∂", nabla: "∇", forall: "∀", exists: "∃", nexists: "∄", neg: "¬",
  lnot: "¬", emptyset: "∅", varnothing: "∅", ell: "ℓ", hbar: "ℏ", Re: "ℜ", Im: "ℑ",
  aleph: "ℵ", wp: "℘", prime: "′", circ: "∘", degree: "°", angle: "∠", triangle: "△",
  Box: "□", square: "□", blacksquare: "■", ldots: "…", dots: "…", dotsc: "…", dotso: "…",
  cdots: "⋯", dotsb: "⋯", vdots: "⋮", ddots: "⋱", langle: "⟨", rangle: "⟩", lceil: "⌈",
  rceil: "⌉", lfloor: "⌊", rfloor: "⌋", vert: "|", lvert: "|", rvert: "|", Vert: "‖",
  lVert: "‖", rVert: "‖", lbrace: "{", rbrace: "}", lbrack: "[", rbrack: "]",
  backslash: "\\", therefore: "∴", because: "∵", top: "⊤", bot: "⊥", sum: "∑", prod: "∏",
  coprod: "∐", int: "∫", iint: "∬", iiint: "∭", oint: "∮", bigcup: "⋃", bigcap: "⋂",
  bigoplus: "⨁", bigotimes: "⨂", checkmark: "✓", dagger: "†", ddagger: "‡", S: "§",
  P: "¶", sharp: "♯", flat: "♭", natural: "♮", complement: "∁", colon: ":",
  quad: "\u2003", qquad: "\u2003\u2003", textendash: "–", textemdash: "—",
  textdegree: "°", euro: "€", pounds: "£", copyright: "©",
};

const FUNCTIONS = new Set([
  "log", "ln", "lg", "exp", "sin", "cos", "tan", "cot", "sec", "csc", "sinh", "cosh", "tanh",
  "arcsin", "arccos", "arctan", "max", "min", "sup", "inf", "lim", "liminf", "limsup", "arg",
  "argmax", "argmin", "det", "dim", "ker", "deg", "gcd", "lcm", "Pr", "hom",
]);

const TEXT_COMMANDS = new Set([
  "text", "textrm", "textnormal", "textit", "textbf", "textsf", "texttt", "textup", "mbox",
  "hbox", "emph",
]);

const STYLE_COMMANDS = new Set([
  "mathrm", "mathbf", "mathit", "mathsf", "mathtt", "mathcal", "mathscr", "mathfrak",
  "boldsymbol", "bm", "operatorname", "boxed",
]);

const SIZING = new Set([
  "left", "right", "middle", "big", "Big", "bigg", "Bigg", "bigl", "bigr", "Bigl", "Bigr",
  "biggl", "biggr", "Biggl", "Biggr", "displaystyle", "textstyle", "scriptstyle", "limits",
  "nolimits", "nonumber", "notag",
]);

/** Combining mark, and whether it goes on every character (bars) or once. */
const ACCENTS: Record<string, [string, boolean]> = {
  hat: ["\u0302", false], widehat: ["\u0302", false], tilde: ["\u0303", false],
  widetilde: ["\u0303", false], bar: ["\u0304", true], overline: ["\u0305", true],
  underline: ["\u0332", true], vec: ["\u20d7", false], dot: ["\u0307", false],
  ddot: ["\u0308", false], acute: ["\u0301", false], grave: ["\u0300", false],
  check: ["\u030c", false], breve: ["\u0306", false],
};

const NEGATED: Record<string, string> = {
  "=": "≠", "∈": "∉", "<": "≮", ">": "≯", "≤": "≰", "≥": "≱", "⊂": "⊄", "⊆": "⊈", "≡": "≢",
  "∼": "≁", "≈": "≉", "∣": "∤",
};

const SUPERSCRIPTS: Record<string, string> = {
  "0": "⁰", "1": "¹", "2": "²", "3": "³", "4": "⁴", "5": "⁵", "6": "⁶", "7": "⁷", "8": "⁸",
  "9": "⁹", "+": "⁺", "-": "⁻", "−": "⁻", "=": "⁼", "(": "⁽", ")": "⁾",
  a: "ᵃ", b: "ᵇ", c: "ᶜ", d: "ᵈ", e: "ᵉ", f: "ᶠ", g: "ᵍ", h: "ʰ", i: "ⁱ", j: "ʲ", k: "ᵏ",
  l: "ˡ", m: "ᵐ", n: "ⁿ", o: "ᵒ", p: "ᵖ", r: "ʳ", s: "ˢ", t: "ᵗ", u: "ᵘ", v: "ᵛ", w: "ʷ",
  x: "ˣ", y: "ʸ", z: "ᶻ", A: "ᴬ", B: "ᴮ", D: "ᴰ", E: "ᴱ", G: "ᴳ", H: "ᴴ", I: "ᴵ", J: "ᴶ",
  K: "ᴷ", L: "ᴸ", M: "ᴹ", N: "ᴺ", O: "ᴼ", P: "ᴾ", R: "ᴿ", T: "ᵀ", U: "ᵁ", V: "ⱽ", W: "ᵂ",
  "β": "ᵝ", "γ": "ᵞ", "δ": "ᵟ", "θ": "ᶿ", "φ": "ᵠ", "χ": "ᵡ",
};

const SUBSCRIPTS: Record<string, string> = {
  "0": "₀", "1": "₁", "2": "₂", "3": "₃", "4": "₄", "5": "₅", "6": "₆", "7": "₇", "8": "₈",
  "9": "₉", "+": "₊", "-": "₋", "−": "₋", "=": "₌", "(": "₍", ")": "₎",
  a: "ₐ", e: "ₑ", h: "ₕ", i: "ᵢ", j: "ⱼ", k: "ₖ", l: "ₗ", m: "ₘ", n: "ₙ", o: "ₒ", p: "ₚ",
  r: "ᵣ", s: "ₛ", t: "ₜ", u: "ᵤ", v: "ᵥ", x: "ₓ", "β": "ᵦ", "γ": "ᵧ", "ρ": "ᵨ", "φ": "ᵩ",
  "χ": "ᵪ",
};
