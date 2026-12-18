# Overpass (self-hosted)

`overpass-latin.woff2`: Overpass variable font, weights 400 to 600, Latin subset (U+0000-00FF plus common punctuation, arrows and the euro sign), OpenType features kept (`tnum`, `zero`).

- Source: `ofl/overpass/Overpass[wght].ttf` in <https://github.com/google/fonts> at commit `8b0a1d0f5983c89bc2b93f1b5fb55f9e252744b5`, SHA-256 `970717df17a7f9911dee45f60695d05bfa9d745fa0a11fc5c348371fa21f0073`.
- Licence: SIL Open Font License 1.1, `OFL.txt` in this folder.
- Rebuild (fontTools 4.57):
  `python3 -m fontTools.varLib.instancer 'Overpass[wght].ttf' wght=400:600 -o limited.ttf`
  `python3 -m fontTools.subset limited.ttf --output-file=overpass-latin.woff2 --flavor=woff2 --layout-features='*' --unicodes=U+0000-00FF,U+0131,U+0152-0153,U+02BB-02BC,U+02C6,U+02DA,U+02DC,U+0304,U+0308,U+0329,U+2000-206F,U+20AC,U+2122,U+2190-2193,U+2212,U+2215,U+FEFF,U+FFFD`
