import { useEffect, useRef, useState, type ReactNode } from "react";

function Brand() {
  return (
    <span className="brand">
      <img className="brand__mark" src={`${import.meta.env.BASE_URL}favicon.svg`} alt="" width={28} height={28} />
      EVE Companion
    </span>
  );
}

/**
 * Page frame: skip link, top bar, and (when signed in) the navigation rail. Below 1024px the rail is
 * a sheet opened from the top bar; from 1024px it is always visible.
 */
export function Shell({ withNav, children }: { withNav: boolean; children: ReactNode }) {
  const [open, setOpen] = useState(false);
  const button = useRef<HTMLButtonElement>(null);

  useEffect(() => {
    if (!open) return;
    const onKey = (event: KeyboardEvent) => {
      if (event.key !== "Escape") return;
      setOpen(false);
      button.current?.focus();
    };
    document.addEventListener("keydown", onKey);
    return () => document.removeEventListener("keydown", onKey);
  }, [open]);

  return (
    <div className={withNav ? "shell shell--with-rail" : "shell"}>
      <a className="skip" href="#main">
        Skip to content
      </a>
      <header className="topbar">
        <Brand />
        {withNav && (
          <button
            ref={button}
            type="button"
            className="button menu-button"
            aria-expanded={open}
            aria-controls="main-nav"
            onClick={() => setOpen((v) => !v)}
          >
            Menu
          </button>
        )}
      </header>
      {withNav && (
        <nav id="main-nav" aria-label="Main" className={open ? "rail rail--open" : "rail"}>
          <Brand />
          <ul className="rail__list">
            <li>
              <a className="rail__link" href="/app/" aria-current="page" onClick={() => setOpen(false)}>
                Overview
              </a>
            </li>
          </ul>
        </nav>
      )}
      <main id="main">{children}</main>
    </div>
  );
}
