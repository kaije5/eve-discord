import type { ButtonHTMLAttributes, AnchorHTMLAttributes } from "react";

type Variant = "primary" | "secondary";
const cls = (variant: Variant) => (variant === "primary" ? "button button--primary" : "button");

export function Button({
  variant = "secondary",
  ...rest
}: { variant?: Variant } & ButtonHTMLAttributes<HTMLButtonElement>) {
  return <button type="button" className={cls(variant)} {...rest} />;
}

export function ButtonLink({
  variant = "secondary",
  ...rest
}: { variant?: Variant } & AnchorHTMLAttributes<HTMLAnchorElement>) {
  return <a className={cls(variant)} {...rest} />;
}
