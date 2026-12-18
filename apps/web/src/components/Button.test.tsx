import { render, screen } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import { Button, ButtonLink } from "./Button";

describe("Button", () => {
  it("keeps the shared classes when a caller adds its own", () => {
    render(
      <>
        <Button className="wide">Save</Button>
        <ButtonLink variant="primary" className="wide" href="/x">
          Go
        </ButtonLink>
      </>,
    );
    expect(screen.getByRole("button", { name: "Save" })).toHaveClass("button", "wide");
    const link = screen.getByRole("link", { name: "Go" });
    expect(link).toHaveClass("button", "button--primary", "wide");
  });
});
