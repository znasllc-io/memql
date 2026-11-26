import { cleanup, render, screen, within } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";

import { ReportView } from "../../src/apps/deployables/packages/ReportView";
import type { AnalysisReport } from "../../src/apps/deployables/packages/rows";

// A package's email/ folder (email as code), as the deploy review says it:
// what the deploy seeds into the package's organization, and each file it will
// skip with the engine's sentence. A package with no email/ folder says nothing
// about emails.

afterEach(cleanup);

function reportWith(email?: AnalysisReport["email"]): AnalysisReport {
  return { name: "fylo", deployables: [], dslDomains: [], problems: [], ok: true, ...(email ? { email } : {}) };
}

const emails = () => screen.getByRole("region", { name: "Emails" });

describe("the deploy review's emails", () => {
  it("says how many templates and whether a brand kit, for the package's organization", () => {
    render(<ReportView report={reportWith({ templates: 11, kit: true, problems: [] })} organization="Fylo" />);
    expect(within(emails()).getByText("11 templates and a brand kit for Fylo.")).toBeTruthy();
    expect(within(emails()).queryByText(/will be skipped/)).toBeNull();
  });

  it("lists each file it will skip, in the engine's words", () => {
    render(
      <ReportView
        report={reportWith({ templates: 1, kit: false, problems: [{ path: "email/templates/x.email.json", message: "The picture file:templates/x/a.png is not in the package." }] })}
        organization="Fylo"
      />,
    );
    expect(within(emails()).getByText("1 template for Fylo.")).toBeTruthy();
    expect(within(emails()).getByText("1 file will be skipped:")).toBeTruthy();
    expect(within(emails()).getByText("email/templates/x.email.json: The picture file:templates/x/a.png is not in the package.")).toBeTruthy();
  });

  it("names the organization only when it knows it, and a kit alone", () => {
    render(<ReportView report={reportWith({ templates: 0, kit: true, problems: [] })} />);
    expect(within(emails()).getByText("A brand kit for the package's organization.")).toBeTruthy();
  });

  it("says what the deploy did with each file, counts the unchanged, and warns of a refusal", () => {
    render(
      <ReportView
        report={reportWith({
          templates: 3,
          kit: true,
          problems: [],
          synced: true,
          unchanged: 2,
          seeded: [
            { path: "templates/welcome.email.json", outcome: "waiting", message: "a newer version is waiting for a person to use or dismiss it" },
            { path: "brand.json", outcome: "failed", message: "saving the brand needs permission to write templates in this organization" },
          ],
        })}
        organization="Fylo"
      />,
    );
    const part = emails();
    expect(within(part).getByText("email/templates/welcome.email.json: a newer version is waiting for a person to use or dismiss it")).toBeTruthy();
    expect(within(part).getByText("2 files not changed")).toBeTruthy();
    expect(within(part).getByText("1 file could not be seeded:")).toBeTruthy();
    expect(within(part).getByText("email/brand.json: saving the brand needs permission to write templates in this organization")).toBeTruthy();
  });

  it("says why nothing was seeded, when the run says", () => {
    render(<ReportView report={reportWith({ templates: 1, kit: false, problems: [], note: "This package belongs to no organization, so its emails were not seeded." })} />);
    expect(within(emails()).getByText("This package belongs to no organization, so its emails were not seeded.")).toBeTruthy();
  });

  it("says nothing about emails for a package with none", () => {
    render(<ReportView report={reportWith()} organization="Fylo" />);
    expect(screen.queryByRole("region", { name: "Emails" })).toBeNull();
  });
});
