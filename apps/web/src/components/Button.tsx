import type { ButtonHTMLAttributes, AnchorHTMLAttributes } from "react";

type Variant = "primary" | "secondary";
const cls = (variant: Variant, extra?: string) =>
  [variant === "primary" ? "button button--primary" : "button", extra].filter(Boolean).join(" ");

export function Button({
  variant = "secondary",
  className,
  ...rest
}: { variant?: Variant } & ButtonHTMLAttributes<HTMLButtonElement>) {
  return <button type="button" {...rest} className={cls(variant, className)} />;
}

export function ButtonLink({
  variant = "secondary",
  className,
  ...rest
}: { variant?: Variant } & AnchorHTMLAttributes<HTMLAnchorElement>) {
  return <a {...rest} className={cls(variant, className)} />;
}
