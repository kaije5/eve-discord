import { useEffect, useRef, useState, type KeyboardEvent as ReactKeyboardEvent, type MouseEvent, type ReactNode } from "react";

export interface NavSubItem {
  id: string;
  label: string;
  description: string;
  to: string;
  /** Transit-line route colour for the round line dot. */
  lineColor: "blue" | "green" | "yellow" | "red";
}

export interface NavMenuGroup {
  id: string;
  label: string;
  items: NavSubItem[];
}

export const NAV_MENUS: NavMenuGroup[] = [
  {
    id: "production",
    label: "Production",
    items: [
      {
        id: "industry",
        label: "Industry",
        description: "Plans, jobs and deliveries",
        to: "/industry",
        lineColor: "red",
      },
      {
        id: "colonies",
        label: "Colonies",
        description: "Extractors, flags and expected yield",
        to: "/colonies",
        lineColor: "green",
      },
      {
        id: "planning",
        label: "Planning",
        description: "Goals, lines and exceptions",
        to: "/planning",
        lineColor: "blue",
      },
      {
        id: "build-planner",
        label: "Build planner",
        description: "Build or buy, part by part",
        to: "/planning/build",
        lineColor: "yellow",
      },
      {
        id: "profit-finder",
        label: "Profit finder",
        description: "What pays best for your time and ISK",
        to: "/planning/profit",
        lineColor: "green",
      },
    ],
  },
  {
    id: "logistics",
    label: "Logistics",
    items: [
      {
        id: "stock",
        label: "Stock",
        description: "Hangars, manual stock and floors",
        to: "/logistics/stock",
        lineColor: "blue",
      },
      {
        id: "obligations",
        label: "Obligations",
        description: "Contracts, appraisals and deadlines",
        to: "/logistics/obligations",
        lineColor: "green",
      },
      {
        id: "trips",
        label: "Trips",
        description: "Holds, manifests and custody",
        to: "/logistics/trips",
        lineColor: "yellow",
      },
    ],
  },
];

function Brand() {
  return (
    <span className="brand">
      <img className="brand__mark" src={`${import.meta.env.BASE_URL}favicon.svg`} alt="" width={28} height={28} />
      <span>EVE Companion</span>
    </span>
  );
}

function Chevron({ open }: { open: boolean }) {
  return (
    <svg
      className={open ? "menubar__chevron menubar__chevron--open" : "menubar__chevron"}
      width="14"
      height="14"
      viewBox="0 0 14 14"
      fill="none"
      aria-hidden="true"
    >
      <path
        d="M3.5 5.25L7 8.75L10.5 5.25"
        stroke="currentColor"
        strokeWidth="1.75"
        strokeLinecap="round"
        strokeLinejoin="round"
      />
    </svg>
  );
}

function fullHref(to: string): string {
  const clean = to.startsWith("/") ? to : `/${to}`;
  return `/app${clean}`;
}

function isRouteActive(currentPath: string, to: string): boolean {
  const norm = currentPath.replace(/\/+$/, "") || "/";
  const target = to.replace(/\/+$/, "") || "/";
  return norm === target || norm.startsWith(`${target}/`);
}

/**
 * Page frame: skip link, top menubar with dropdown submenus (and mobile drawer below 768px),
 * and main content area.
 */
export function Shell({
  withNav,
  currentPath = "/settings",
  activeCharacterName,
  onNavigate,
  children,
}: {
  withNav: boolean;
  /** Route path relative to `/app` (e.g. `/settings`, `/logistics/stock`). */
  currentPath?: string;
  /** Name of the currently selected character, shown in the top bar. */
  activeCharacterName?: string | null;
  /** Client-side navigation handler (e.g. TanStack Router navigate). */
  onNavigate?: (to: string) => void;
  children: ReactNode;
}) {
  const [mobileOpen, setMobileOpen] = useState(false);
  const [openMenu, setOpenMenu] = useState<string | null>(null);
  const mobileButton = useRef<HTMLButtonElement>(null);
  const headerRef = useRef<HTMLElement>(null);
  const triggerRefs = useRef<Record<string, HTMLButtonElement | null>>({});

  // Close open dropdowns on outside click.
  useEffect(() => {
    if (!openMenu) return;
    const onPointerDown = (event: PointerEvent) => {
      if (headerRef.current && !headerRef.current.contains(event.target as Node)) {
        setOpenMenu(null);
      }
    };
    document.addEventListener("pointerdown", onPointerDown);
    return () => document.removeEventListener("pointerdown", onPointerDown);
  }, [openMenu]);

  // Close open menus on Escape and return focus to the control that opened them.
  useEffect(() => {
    if (!openMenu && !mobileOpen) return;
    const onKey = (event: KeyboardEvent) => {
      if (event.key !== "Escape") return;
      if (openMenu) {
        const trigger = triggerRefs.current[openMenu];
        setOpenMenu(null);
        trigger?.focus();
      } else if (mobileOpen) {
        setMobileOpen(false);
        mobileButton.current?.focus();
      }
    };
    document.addEventListener("keydown", onKey);
    return () => document.removeEventListener("keydown", onKey);
  }, [openMenu, mobileOpen]);

  const handleLinkClick = (event: MouseEvent<HTMLAnchorElement>, to: string) => {
    if (event.metaKey || event.ctrlKey || event.shiftKey || event.altKey || event.button !== 0) {
      return;
    }
    setOpenMenu(null);
    setMobileOpen(false);
    if (onNavigate) {
      event.preventDefault();
      onNavigate(to);
    }
  };

  const handleSubmenuKeyDown = (event: ReactKeyboardEvent<HTMLDivElement>) => {
    const links = Array.from(event.currentTarget.querySelectorAll<HTMLAnchorElement>("a[href]"));
    if (links.length === 0) return;
    const index = links.indexOf(document.activeElement as HTMLAnchorElement);
    if (event.key === "ArrowDown") {
      event.preventDefault();
      links[(index + 1) % links.length]?.focus();
    } else if (event.key === "ArrowUp") {
      event.preventDefault();
      links[(index - 1 + links.length) % links.length]?.focus();
    } else if (event.key === "Home") {
      event.preventDefault();
      links[0]?.focus();
    } else if (event.key === "End") {
      event.preventDefault();
      links[links.length - 1]?.focus();
    }
  };

  const todayActive = (currentPath.replace(/\/+$/, "") || "/") === "/";
  const financeActive = isRouteActive(currentPath, "/finance");
  const settingsActive = isRouteActive(currentPath, "/settings");

  return (
    <div className="shell">
      <a className="skip" href="#main">
        Skip to content
      </a>
      <header ref={headerRef} className="topbar">
        <div className="topbar__inner">
          {withNav ? (
            <a
              className="brand-link"
              href={fullHref("/")}
              onClick={(e) => handleLinkClick(e, "/")}
            >
              <Brand />
            </a>
          ) : (
            <Brand />
          )}

          {withNav && (
            <>
              <nav id="main-nav" aria-label="Main" className="menubar">
                <ul className="menubar__list">
                  <li className="menubar__item">
                    <a
                      className={todayActive ? "menubar__link menubar__link--active" : "menubar__link"}
                      href={fullHref("/")}
                      aria-current={todayActive ? "page" : undefined}
                      onClick={(e) => handleLinkClick(e, "/")}
                    >
                      Today
                    </a>
                  </li>
                  {NAV_MENUS.map((group) => {
                    const groupActive = group.items.some((item) => isRouteActive(currentPath, item.to));
                    const isOpen = openMenu === group.id;
                    const panelId = `nav-submenu-${group.id}`;
                    return (
                      <li key={group.id} className="menubar__item">
                        <button
                          ref={(el) => {
                            triggerRefs.current[group.id] = el;
                          }}
                          type="button"
                          className={
                            groupActive
                              ? "menubar__trigger menubar__trigger--active"
                              : "menubar__trigger"
                          }
                          aria-expanded={isOpen}
                          aria-controls={panelId}
                          onClick={() => setOpenMenu((cur) => (cur === group.id ? null : group.id))}
                          onKeyDown={(e) => {
                            if (e.key === "ArrowDown" && !isOpen) {
                              e.preventDefault();
                              setOpenMenu(group.id);
                              requestAnimationFrame(() => {
                                document.querySelector<HTMLAnchorElement>(`#${panelId} a`)?.focus();
                              });
                            }
                          }}
                        >
                          <span>{group.label}</span>
                          <Chevron open={isOpen} />
                        </button>
                        {isOpen && (
                          <div
                            id={panelId}
                            className="submenu"
                            onKeyDown={handleSubmenuKeyDown}
                          >
                            <ul className="submenu__list">
                              {group.items.map((item) => {
                                const active = isRouteActive(currentPath, item.to);
                                return (
                                  <li key={item.id}>
                                    <a
                                      className={active ? "submenu__link submenu__link--active" : "submenu__link"}
                                      href={fullHref(item.to)}
                                      aria-current={active ? "page" : undefined}
                                      onClick={(e) => handleLinkClick(e, item.to)}
                                    >
                                      <span
                                        className={`route-dot route-dot--${item.lineColor}${active ? " route-dot--filled" : ""}`}
                                        aria-hidden="true"
                                      />
                                      <span className="submenu__text">
                                        <span className="submenu__title">{item.label}</span>
                                        <span className="submenu__desc">{item.description}</span>
                                      </span>
                                    </a>
                                  </li>
                                );
                              })}
                            </ul>
                          </div>
                        )}
                      </li>
                    );
                  })}
                  <li className="menubar__item">
                    <a
                      className={financeActive ? "menubar__link menubar__link--active" : "menubar__link"}
                      href={fullHref("/finance")}
                      aria-current={financeActive ? "page" : undefined}
                      onClick={(e) => handleLinkClick(e, "/finance")}
                    >
                      Finance
                    </a>
                  </li>
                  <li className="menubar__item">
                    <a
                      className={settingsActive ? "menubar__link menubar__link--active" : "menubar__link"}
                      href={fullHref("/settings")}
                      aria-current={settingsActive ? "page" : undefined}
                      onClick={(e) => handleLinkClick(e, "/settings")}
                    >
                      Settings
                    </a>
                  </li>
                </ul>
              </nav>

              <div className="topbar__right">
                {activeCharacterName && (
                  <a
                    className="pilot-pill"
                    href={fullHref("/settings")}
                    title={`Active character: ${activeCharacterName}`}
                    onClick={(e) => handleLinkClick(e, "/settings")}
                  >
                    <span className="route-dot route-dot--blue route-dot--filled" aria-hidden="true" />
                    <span className="pilot-pill__name">{activeCharacterName}</span>
                  </a>
                )}
                <button
                  ref={mobileButton}
                  type="button"
                  className="button menu-button"
                  aria-expanded={mobileOpen}
                  aria-controls="mobile-nav"
                  onClick={() => setMobileOpen((v) => !v)}
                >
                  Menu
                </button>
              </div>
            </>
          )}
        </div>

        {withNav && mobileOpen && (
          <nav id="mobile-nav" aria-label="Main navigation" className="mobile-nav">
            <div className="mobile-nav__group">
              <ul className="mobile-nav__list">
                <li>
                  <a
                    className={todayActive ? "mobile-nav__link mobile-nav__link--active" : "mobile-nav__link"}
                    href={fullHref("/")}
                    aria-current={todayActive ? "page" : undefined}
                    onClick={(e) => handleLinkClick(e, "/")}
                  >
                    Today
                  </a>
                </li>
              </ul>
            </div>
            {NAV_MENUS.map((group) => (
              <div key={group.id} className="mobile-nav__group">
                <p className="mobile-nav__heading">{group.label}</p>
                <ul className="mobile-nav__list">
                  {group.items.map((item) => {
                    const active = isRouteActive(currentPath, item.to);
                    return (
                      <li key={item.id}>
                        <a
                          className={active ? "mobile-nav__link mobile-nav__link--active" : "mobile-nav__link"}
                          href={fullHref(item.to)}
                          aria-current={active ? "page" : undefined}
                          onClick={(e) => handleLinkClick(e, item.to)}
                        >
                          <span
                            className={`route-dot route-dot--${item.lineColor}${active ? " route-dot--filled" : ""}`}
                            aria-hidden="true"
                          />
                          <span>{item.label}</span>
                        </a>
                      </li>
                    );
                  })}
                </ul>
              </div>
            ))}
            <div className="mobile-nav__group">
              <ul className="mobile-nav__list">
                <li>
                  <a
                    className={financeActive ? "mobile-nav__link mobile-nav__link--active" : "mobile-nav__link"}
                    href={fullHref("/finance")}
                    aria-current={financeActive ? "page" : undefined}
                    onClick={(e) => handleLinkClick(e, "/finance")}
                  >
                    Finance
                  </a>
                </li>
                <li>
                  <a
                    className={settingsActive ? "mobile-nav__link mobile-nav__link--active" : "mobile-nav__link"}
                    href={fullHref("/settings")}
                    aria-current={settingsActive ? "page" : undefined}
                    onClick={(e) => handleLinkClick(e, "/settings")}
                  >
                    Settings
                  </a>
                </li>
              </ul>
            </div>
            {activeCharacterName && (
              <p className="mobile-nav__pilot muted">
                Active character: <strong>{activeCharacterName}</strong>
              </p>
            )}
          </nav>
        )}
      </header>
      <main id="main">{children}</main>
    </div>
  );
}
