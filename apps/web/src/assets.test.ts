import { describe, expect, it } from "vitest";
import html from "../index.html?raw";
import licence from "./fonts/OFL.txt?raw";

const publicFiles = Object.keys(import.meta.glob("../public/*", { query: "?url" })).map((p) => p.split("/").pop());
const fontFiles = Object.keys(import.meta.glob("./fonts/*", { query: "?url" })).map((p) => p.split("/").pop());

describe("page head", () => {
  it("links an SVG favicon, a PNG touch icon and an ICO fallback that exist in public/", () => {
    for (const [rel, file] of [
      ["icon", "favicon.svg"],
      ["alternate icon", "favicon.ico"],
      ["apple-touch-icon", "apple-touch-icon.png"],
    ] as const) {
      expect(html).toMatch(new RegExp(`<link[^>]*rel="${rel}"[^>]*href="/${file}"`));
      expect(publicFiles, file).toContain(file);
    }
  });

  it("keeps the page free of inline scripts, styles and third-party hosts (CSP)", () => {
    expect(html).not.toMatch(/<style|style="|<script(?![^>]*src=)/);
    expect(html).not.toMatch(/https?:\/\//);
  });

  it("ships the Overpass font and its licence with the app", () => {
    expect(fontFiles).toContain("overpass-latin.woff2");
    expect(licence).toContain("SIL OPEN FONT LICENSE");
  });
});
