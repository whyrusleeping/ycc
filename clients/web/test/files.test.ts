// File browser logic: route locations (path, session, line fragment) and
// their round trip through paths.files, the lazily loaded tree, line
// splitting/targets, go-to-line parsing, and preview helpers. Mirrors
// YccKit's FileBrowsingTests where they overlap.
import { describe, expect, it } from "vitest";
import { paths } from "../src/app/paths";
import {
  clampLines,
  expandTo,
  expiryLabel,
  flattenTree,
  isMarkdownPath,
  isRasterPreviewType,
  isSvgPath,
  parseFileLocation,
  parseGoToLine,
  resolveVideoUrl,
  splitLines,
  svgDataUrl,
  toggle,
  type TreeEntry,
} from "../src/features/files/model";
import { fromCodeSpan, fromLink, transcriptLinkContext } from "../src/features/files/fileReference";

describe("file locations", () => {
  it("parses the splat, the session query, and a line fragment", () => {
    expect(parseFileLocation("internal/a.go", "?session=s_1", "#L12-L20")).toEqual({
      path: "internal/a.go",
      session: "s_1",
      lines: { start: 12, end: 20 },
    });
    expect(parseFileLocation("", "", "")).toEqual({ path: "", session: "", lines: null });
    expect(parseFileLocation("docs/", "", "#L3").lines).toEqual({ start: 3, end: 3 });
    expect(parseFileLocation("a/./b//c.go", "", "").path).toBe("a/b/c.go");
    // Escapes fall back to the root; junk fragments target nothing.
    expect(parseFileLocation("../../etc/passwd", "", "").path).toBe("");
    expect(parseFileLocation("a.go", "", "#top").lines).toBeNull();
  });

  it("builds file routes that parse back to the same location", () => {
    const url = paths.files("my proj", "dir/a b.go", { session: "s_x", lines: { start: 4, end: 9 } });
    expect(url).toBe("/p/my%20proj/files/dir/a%20b.go?session=s_x#L4-L9");
    const u = new URL(url, "http://h");
    const splat = decodeURIComponent(u.pathname.replace(/^\/p\/[^/]+\/files\/?/, ""));
    expect(parseFileLocation(splat, u.search, u.hash)).toEqual({ path: "dir/a b.go", session: "s_x", lines: { start: 4, end: 9 } });
    expect(paths.files("p")).toBe("/p/p/files");
    expect(paths.files("p", "a.go", { lines: { start: 3, end: 3 } })).toBe("/p/p/files/a.go#L3");
    expect(paths.files(null)).toBe("/files");
    expect(paths.files(null, "", { session: "s_1" })).toBe("/files?session=s_1");
  });

  it("opens a transcript reference at its line, against the session", () => {
    // What a transcript click hands the viewer: root-relative path + lines.
    const ctx = transcriptLinkContext("alpha", "s_ws", ["/srv/alpha", "/srv/worktrees/ws1"]);
    expect(fromCodeSpan("notes/wsref.md:3", ctx)).toEqual({ path: "notes/wsref.md", isDirectory: false, lines: { start: 3, end: 3 } });
    // An absolute path inside the session's worktree is stripped to its root-relative form.
    expect(fromLink("/srv/worktrees/ws1/notes/wsref.md#L2-L3", ctx)).toEqual({
      path: "notes/wsref.md",
      isDirectory: false,
      lines: { start: 2, end: 3 },
    });
    // Relative links inside a markdown file resolve against its directory.
    expect(fromLink("../spec.md", { ...ctx, baseDirectory: "docs/design" })?.path).toBe("docs/spec.md");
  });
});

describe("file tree", () => {
  const root: TreeEntry[] = [
    { name: "cmd", isDir: true },
    { name: "internal", isDir: true },
    { name: "go.mod", isDir: false },
    { name: "bin", isDir: true, ignored: true },
  ];
  const internal: TreeEntry[] = [
    { name: "web", isDir: true },
    { name: "a.go", isDir: false },
  ];

  it("flattens expanded, loaded directories depth-first", () => {
    const listings = new Map([
      ["", root],
      ["internal", internal],
    ]);
    const rows = flattenTree(listings, new Set(["internal", "internal/web"]));
    expect(rows.map((r) => `${"  ".repeat(r.depth)}${r.name}${r.expanded ? "*" : ""}${r.loading ? "…" : ""}`)).toEqual([
      "cmd",
      "internal*",
      "  web*…",
      "  a.go",
      "go.mod",
      "bin",
    ]);
    expect(rows.find((r) => r.name === "bin")?.ignored).toBe(true);
    expect(rows.find((r) => r.name === "a.go")?.path).toBe("internal/a.go");
  });

  it("shows nothing before the root listing arrives", () => {
    expect(flattenTree(new Map(), new Set(["a"]))).toEqual([]);
  });

  it("collapsed directories hide their loaded children", () => {
    const listings = new Map([
      ["", root],
      ["internal", internal],
    ]);
    expect(flattenTree(listings, new Set()).map((r) => r.name)).toEqual(["cmd", "internal", "go.mod", "bin"]);
  });

  it("expands to a path and toggles", () => {
    expect([...expandTo(new Set(), "internal/web/web.go", false)]).toEqual(["internal", "internal/web"]);
    expect([...expandTo(new Set(["cmd"]), "internal/web", true)].sort()).toEqual(["cmd", "internal", "internal/web"]);
    expect([...expandTo(new Set(), "", true)]).toEqual([]);
    expect([...toggle(new Set(["a"]), "a")]).toEqual([]);
    expect([...toggle(new Set(), "a")]).toEqual(["a"]);
  });
});

describe("file contents", () => {
  it("splits lines on LF and CRLF without a phantom last line", () => {
    expect(splitLines("")).toEqual([]);
    expect(splitLines("a\nb\n")).toEqual(["a", "b"]);
    expect(splitLines("a\r\nb")).toEqual(["a", "b"]);
    expect(splitLines("a\n\n")).toEqual(["a", ""]);
    expect(splitLines("\n")).toEqual([""]);
  });

  it("clamps a target range to the file", () => {
    expect(clampLines({ start: 3, end: 9 }, 5)).toEqual({ start: 3, end: 5 });
    expect(clampLines({ start: 6, end: 6 }, 5)).toBeNull();
    expect(clampLines(null, 5)).toBeNull();
    expect(clampLines({ start: 1, end: 1 }, 0)).toBeNull();
  });

  it("parses go-to-line input", () => {
    expect(parseGoToLine("12")).toEqual({ start: 12, end: 12 });
    expect(parseGoToLine(" L7 ")).toEqual({ start: 7, end: 7 });
    expect(parseGoToLine("12-20")).toEqual({ start: 12, end: 20 });
    expect(parseGoToLine("12:L20")).toEqual({ start: 12, end: 20 });
    expect(parseGoToLine("20-12")).toEqual({ start: 20, end: 20 });
    for (const bad of ["", "0", "x", "-3", "1.5"]) expect(parseGoToLine(bad), bad).toBeNull();
  });

  it("knows markdown", () => {
    expect(isMarkdownPath("docs/README.md")).toBe(true);
    expect(isMarkdownPath("a.MARKDOWN")).toBe(true);
    expect(isMarkdownPath("a.mdx")).toBe(true);
    expect(isMarkdownPath("a.go")).toBe(false);
  });

  it("renders SVG through a data: URL and only rasters through blob: URLs", () => {
    expect(isSvgPath("assets/Logo.SVG")).toBe(true);
    expect(isSvgPath("a.svgz")).toBe(false);
    // "#" (colors) must be escaped or the URL ends at the fragment.
    const url = svgDataUrl('<svg fill="#fff"/>');
    expect(url.startsWith("data:image/svg+xml;charset=utf-8,")).toBe(true);
    expect(url).not.toContain("#");
    expect(decodeURIComponent(url.slice(url.indexOf(",") + 1))).toBe('<svg fill="#fff"/>');
    for (const t of ["image/png", "image/bmp", "image/x-icon", "image/avif", "IMAGE/HEIC"]) expect(isRasterPreviewType(t), t).toBe(true);
    for (const t of ["image/svg+xml", "text/html", "application/pdf", ""]) expect(isRasterPreviewType(t), t).toBe(false);
  });

  it("allows only the daemon-relative video endpoint and preserves its signed query", () => {
    const origin = "https://daemon.example:8787";
    const path = "/file-video?ticket=a%2Fb%2B2&exp=1234";
    expect(resolveVideoUrl(path, origin)).toBe(origin + path);
    for (const url of [
      "", "/file-video?", `${origin}${path}`, `//other.example${path}`, `/\\other.example${path}`,
      "file-video?ticket=a", "/assets/file-video?ticket=a", "/file-video/../settings?ticket=a",
      "/file-video?ticket=a#fragment", "javascript:alert(1)",
    ]) expect(resolveVideoUrl(url, origin), url).toBeNull();
  });

  it("labels a publication's expiry in whole units left", () => {
    const now = Date.parse("2026-01-01T00:00:00Z");
    const at = (s: number) => new Date(now + s * 1000).toISOString();
    expect(expiryLabel("", now)).toBe("never expires");
    expect(expiryLabel(at(30 * 86400 - 5), now)).toBe("expires in 29 days");
    expect(expiryLabel(at(86400), now)).toBe("expires in 24 hours");
    expect(expiryLabel(at(30), now)).toBe("expires in 1 minute");
    expect(expiryLabel(at(-1), now)).toBe("expired");
  });
});
