import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it } from "vitest";
import { InfoTip } from "./InfoTip";

describe("InfoTip", () => {
  it("is a button named for its option and starts closed", () => {
    render(<InfoTip label="Active character">Filters the pages to this pilot.</InfoTip>);
    const button = screen.getByRole("button", { name: "About Active character" });
    expect(button).toHaveAttribute("aria-expanded", "false");
    expect(screen.queryByText(/filters the pages/i)).toBeNull();
  });

  it("opens its text, links it to the button and closes again on a second press", async () => {
    const user = userEvent.setup();
    render(<InfoTip label="Active character">Filters the pages to this pilot.</InfoTip>);
    const button = screen.getByRole("button", { name: "About Active character" });
    await user.click(button);
    expect(button).toHaveAttribute("aria-expanded", "true");
    const note = screen.getByText(/filters the pages/i);
    expect(note).toHaveAttribute("role", "note");
    expect(button.getAttribute("aria-controls")).toBe(note.id);
    await user.click(button);
    expect(screen.queryByText(/filters the pages/i)).toBeNull();
  });

  it("closes on Escape and keeps focus on the button", async () => {
    const user = userEvent.setup();
    render(<InfoTip label="Sign out">Ends this session.</InfoTip>);
    const button = screen.getByRole("button", { name: "About Sign out" });
    await user.click(button);
    await user.keyboard("{Escape}");
    expect(screen.queryByText(/ends this session/i)).toBeNull();
    expect(button).toHaveFocus();
  });

  it("gives each bubble its own id", async () => {
    const user = userEvent.setup();
    render(
      <>
        <InfoTip label="One">First.</InfoTip>
        <InfoTip label="Two">Second.</InfoTip>
      </>,
    );
    await user.click(screen.getByRole("button", { name: "About One" }));
    await user.click(screen.getByRole("button", { name: "About Two" }));
    expect(screen.getByText("First.").id).not.toBe(screen.getByText("Second.").id);
  });
});
