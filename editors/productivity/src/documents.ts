import { UserInputError } from "./problems.js";
import {
  buildLibraryArtifactForFile, buildLibraryRemoveDocumentAnnotation,
  buildLibraryDocumentNotes, buildLibraryAddDocumentNote, buildLibraryDocumentHistory, buildLibraryDocumentVersion, buildLibraryForkDocumentVersion, buildCancelGoal, buildLibraryModifyRevisionItem, buildLibraryArtifactById, buildLibraryFileById, buildGeneratedOutputById,
  buildTemplateById, buildCampaignSaveTemplate, buildDocumentVersions, buildEditDocument, buildLibraryDocumentReview, buildLibraryAddDocumentComment, buildLibraryRequestDocumentRevision, buildLibraryDocumentRevisionStatus, buildDecideApproval,
} from "@znasllc-io/memql-sdk-core/client";
import type { ConnectionLease, EditorConnectionAPI } from "../../vscode/src/connection/api.js";
import { writeEmail } from "./emailDocument.js";

/** A "new-email" resource is a page, not a file: its id is the organization (a bare account id) it opens for and its name is the tab title. */
export interface Resource { domain: string; kind: "artifacts" | "templates" | "new-email"; id: string; name: string }
export function resourceFrom(uri: string): Resource {
  const parsed = new URL(uri);
  const segments = parsed.pathname.split("/").filter(Boolean).map(decodeURIComponent);
  if (parsed.protocol !== "memql-file:" || parsed.username || parsed.password || parsed.port || parsed.search || parsed.hash ||
      !parsed.hostname || segments.length !== 3 || !["artifacts", "templates", "new-email"].includes(segments[0]) || !/^[\w-]{1,160}$/.test(segments[1])) {
    throw new UserInputError("Invalid MemQL file link.");
  }
  if (segments[0] === "new-email" && (!/^\/new-email\/[A-Za-z0-9_-]{1,160}\/[^/]+$/.test(parsed.pathname) || !/^[A-Za-z0-9.-]+$/.test(parsed.host) || /^memql-file:\/\/[^/]*:/.test(uri))) throw new UserInputError("Invalid MemQL file link.");
  if (!segments[2] || /[\\/\u0000-\u001f\u007f]/.test(segments[2])) throw new UserInputError("Invalid file name.");
  return { domain: parsed.hostname.toLowerCase(), kind: segments[0] as Resource["kind"], id: segments[1], name: segments[2] };
}
/** Why a New email link is never read, saved or written: the page it opens has no bytes. */
export const NEW_EMAIL_IS_A_PAGE = "A New email link opens a page, not a file.";
/**
 * The link that opens the New email page for one organization (a bare account id): three path segments
 * and no query, so it fits the grammar every validator enforces. clients/os/src/items/editorPreference.ts
 * builds this same string, byte for byte; change the link in both places or in neither.
 */
export function newEmailResource(domain: string, accountId: string): string {
  const host = domain.toLowerCase();
  const link = `memql-file://${host}/new-email/${accountId}/${encodeURIComponent("New email")}`;
  let parsed: Resource | undefined;
  try { parsed = resourceFrom(link); } catch { /* not a link; refused below */ }
  // The id is checked as written (resourceFrom decodes, so "%61" would read as "a"), and the host must
  // come back as given: a slash in it would have reshaped the link.
  if (!/^[A-Za-z0-9.-]+$/.test(domain) || !/^[\w-]{1,160}$/.test(accountId) || parsed?.domain !== host) throw new UserInputError("Invalid MemQL file link.");
  return link;
}
export function isZip(name: string, mime = "", bytes?: Uint8Array): boolean {
  return /\.zip$/i.test(name) || /^(application\/zip|application\/x-zip-compressed)(;|$)/i.test(mime) ||
    !!(bytes && bytes[0] === 0x50 && bytes[1] === 0x4b && ((bytes[2] === 3 && bytes[3] === 4) || (bytes[2] === 5 && bytes[3] === 6) || (bytes[2] === 7 && bytes[3] === 8)));
}
export interface OpenDocument {
  resource: Resource; lease: ConnectionLease; content: Uint8Array; mime: string;
  sourceId: string; kind: string; version: number; revision?: string;
  /** A template's own: its name, organization and status, and its purpose when it has one (none is marketing). */
  template?: { name: string; accountId: string; status: string; purpose?: string; pending?: true };
  /** A template MemQL wrote (or is writing) from a description; the others have none. */
  composition?: Composition;
  /** The organizations a Library file is labelled with (artifacts only; empty when it has none). */
  accountIds?: string[];
}
/**
 * What the editor needs of a template's composition: whether MemQL is still writing it, since when, the cluster's sentence
 * when it failed, and its notes: one sentence for each file it left out, and why.
 */
export interface Composition { state: "writing" | "done" | "failed"; startedAt: string; error: string; notes: string[] }
/** A composition as the cluster keeps it on a template row, or nothing for a template that has none or one in a state this editor does not know. */
export function readComposition(value: unknown): Composition | undefined {
  if (typeof value !== "object" || value === null || Array.isArray(value)) return undefined;
  const row = value as Record<string, unknown>;
  const state = row.state;
  if (state !== "writing" && state !== "done" && state !== "failed") return undefined;
  const notes = Array.isArray(row.notes) ? row.notes.filter((note): note is string => typeof note === "string" && note !== "") : [];
  return { state, startedAt: typeof row.startedAt === "string" ? row.startedAt : "", error: typeof row.error === "string" ? row.error : "", notes };
}
/**
 * A person's save or publish of a template whose composition failed ends the failure, as the cluster does: the email is
 * theirs, so nothing offers to write it again. The reason and the notes stay. Anything else is left as it is.
 */
export function endedByAPerson(composition: Composition | undefined): Composition | undefined {
  return composition?.state === "failed" ? { ...composition, state: "done" } : composition;
}
/** Whether the file system answers Readonly for an opened document: not a file, a generated output or a template, or a template MemQL is writing. */
export function isReadOnly(doc: OpenDocument): boolean {
  if (doc.kind === "campaign_template" && doc.composition?.state === "writing") return true;
  return !["file", "generated_output", "campaign_template"].includes(doc.kind);
}
const text = (row: Record<string, unknown>, field: string) => typeof row[field] === "string" ? row[field] as string : "";
/** A template row's pendingVersion is a version waiting when it has a content hash; {} is one used or dismissed. */
const isPendingVersion = (value: unknown): boolean =>
  typeof value === "object" && value !== null && !Array.isArray(value) && typeof (value as Record<string, unknown>).contentHash === "string" && (value as Record<string, unknown>).contentHash !== "";
/** What a template opens as: its document when it has one, else the custom email its bodies make, written as every email file is. */
function templateText(row: Record<string, unknown>): string {
  const document = row.document;
  if (document && typeof document === "object" && !Array.isArray(document)) return writeEmail(document as Record<string, unknown>);
  const preheader = text(row, "preheader");
  return writeEmail({ subject: text(row, "subject"), ...(preheader ? { preheader } : {}), textBody: text(row, "textBody"), htmlBody: text(row, "htmlBody") });
}

export class Documents {
  constructor(private readonly api: EditorConnectionAPI) {}
  async createFile(lease: ConnectionLease, name: string, mime: string, content: Uint8Array): Promise<string> {
    if (!name.trim() || name.length > 160 || /[\\/\u0000-\u001f]/.test(name)) throw new UserInputError("Use a file name without slashes or control characters.");
    const result = await this.api.uploadFile(lease, name, mime, content);
    // The upload receipt precedes the asynchronously indexed Files artifact.
    // Resolve that exact receipt; never upload again while waiting for its link.
    let artifactId = result.artifactId;
    for (let attempt = 0; !artifactId && attempt < 10; attempt++) {
      const rows = await this.api.execute(lease, "libraryArtifactForFile", buildLibraryArtifactForFile({ fileId: result.fileId }));
      artifactId = text(rows[0] ?? {}, "id");
      if (!artifactId) await new Promise(resolve => setTimeout(resolve, 500));
    }
    if (!artifactId) throw new UserInputError("The file is saved in Files, but its editor link is still being prepared. Open it from Files when it appears.");
    if (!/^[\w-]{1,160}$/.test(artifactId)) throw new Error("The cluster returned an invalid file link. The uploaded file remains in Files.");
    const uri = `memql-file://${lease.domain}/artifacts/${artifactId}/${encodeURIComponent(name)}`;
    resourceFrom(uri);
    return uri;
  }
  async read(uri: string, openedLease?: ConnectionLease): Promise<OpenDocument> {
    const resource = resourceFrom(uri);
    if (resource.kind === "new-email") throw new Error(NEW_EMAIL_IS_A_PAGE);
    const lease = openedLease ?? await this.api.connect(resource.domain);
    if (lease.domain !== resource.domain) throw new UserInputError("This file belongs to another cluster.");
    if (resource.kind === "templates") {
      const row = (await this.api.execute(lease, "templateById", buildTemplateById({ templateId: resource.id })))[0];
      if (!row) throw new UserInputError("Template not found or unavailable to your organization.");
      const revision = text(row, "createdAt");
      if (!revision) throw new Error("The cluster did not return the template revision.");
      const content = new TextEncoder().encode(templateText(row));
      return { resource, lease, content, mime: "application/json", sourceId: resource.id, kind: "campaign_template", version: 0, revision,
        template: { name: text(row,"name"), accountId: text(row,"accountId"), status: text(row,"status"), ...(text(row,"purpose") ? { purpose: text(row,"purpose") } : {}),
          // Email as code: a newer version from the package waits exactly when pendingVersion has a content hash.
          ...(isPendingVersion(row.pendingVersion) ? { pending: true as const } : {}) },
        ...(readComposition(row.composition) ? { composition: readComposition(row.composition) } : {}) };
    }
    const artifact = (await this.api.execute(lease, "libraryArtifactById", buildLibraryArtifactById({ artifactId: resource.id })))[0];
    if (!artifact || artifact.archived) throw new UserInputError("File not found or unavailable to your account.");
    const sourceId = text(artifact, "sourceConceptRef");
    const kind = text(artifact, "kind");
    const accountIds = Array.isArray(artifact.accountIds) ? artifact.accountIds.filter((id): id is string => typeof id === "string") : [];
    let mime = text(artifact, "mimeType");
    let version = 0;
    let revision: string | undefined;
    let content: Uint8Array;
    if (kind === "file") {
      const file = (await this.api.execute(lease, "libraryFileById", buildLibraryFileById({ fileId: sourceId })))[0];
      if (!file) throw new UserInputError("File not found or unavailable to your account.");
      // A failed upload retains a row and its intended key, but no readable
      // object URL. Analysis can also fail AFTER storage, so status alone
      // must not prevent reading bytes that were successfully saved.
      if (text(file, "status") === "failed" && !text(file, "blobUrl").includes("://")) {
        throw new UserInputError("This upload did not finish. Upload the original file again from Files.");
      }
      mime = text(file, "mimeType") || mime;
      resource.name = text(file, "name") || resource.name;
      version = typeof file.versionNumber === "number" && file.versionNumber > 0 ? file.versionNumber : 1;
      content = await this.api.readBytes(lease, resource.id, version);
      revision = `file:${version}`;
    } else if (kind === "generated_output") {
      const output = (await this.api.execute(lease, "generatedOutputById", buildGeneratedOutputById({ outputId: sourceId })))[0];
      if (!output) throw new UserInputError("Document not found or unavailable to your account.");
      const versions = await this.api.execute(lease, "documentVersions", buildDocumentVersions({ documentId: sourceId }));
      version = Math.max(0, ...versions.map(row => Number(row.versionNumber) || 0));
      content = new TextEncoder().encode(text(output, "body"));
      revision = text(output, "createdAt");
      if (!revision) throw new Error("The cluster did not return this document's revision.");
    } else {
      content = await this.api.readBytes(lease, resource.id);
    }
    return { resource, lease, sourceId, kind, content, mime, version, revision, accountIds };
  }
  async history(document: OpenDocument, beforeVersion?: number): Promise<Record<string, unknown>> {
    const rows = await this.api.execute(document.lease, "libraryDocumentHistory", buildLibraryDocumentHistory({artifactId:document.resource.id,beforeVersion}));
    if (!rows[0]) throw new Error("Version history could not be loaded.");
    return rows[0];
  }
  async version(document: OpenDocument, versionNumber: number): Promise<{version:number;revision:string;content:string}> {
    const row = (await this.api.execute(document.lease,"libraryDocumentVersion",buildLibraryDocumentVersion({artifactId:document.resource.id,versionNumber})))[0];
    if (!row || row.version !== versionNumber || typeof row.content !== "string" || typeof row.revision !== "string") throw new Error("This version could not be opened.");
    return row as {version:number;revision:string;content:string};
  }
  async fork(document: OpenDocument, versionNumber:number, revision:string, name:string, requestId:string):Promise<string> {
    const row=(await this.api.execute(document.lease,"libraryForkDocumentVersion",buildLibraryForkDocumentVersion({artifactId:document.resource.id,versionNumber,revision,name,requestId})))[0];
    if (!row || typeof row.artifactId!=="string" || !/^[\w-]{1,160}$/.test(row.artifactId) || typeof row.name!=="string") throw new Error("The branch was not confirmed. Retry to recover it.");
    return this.artifactURI(document, row.artifactId, row.name);
  }
  artifactURI(document: OpenDocument, id:string, name:string):string {
    if (!/^[\w-]{1,160}$/.test(id)) throw new UserInputError("Invalid document link.");
    const filename=/\.(md|markdown)$/i.test(name)?name:name+".md";
    return `memql-file://${document.resource.domain}/artifacts/${id}/${encodeURIComponent(filename)}`;
  }
  async removeAnnotation(document: OpenDocument, commentId: string): Promise<void> {
    const row = (await this.api.execute(document.lease, "libraryRemoveDocumentAnnotation", buildLibraryRemoveDocumentAnnotation({artifactId:document.resource.id,commentId})))[0];
    if (!row?.removed) throw new Error("Deletion was not confirmed. Try again.");
  }
  async notes(document:OpenDocument):Promise<Record<string,unknown>> {
    const row=(await this.api.execute(document.lease,"libraryDocumentNotes",buildLibraryDocumentNotes({artifactId:document.resource.id})))[0];
    if(!row)throw new Error("Your notes could not be loaded.");return row;
  }
  async note(document:OpenDocument,anchor:Record<string,unknown>,body:string,requestId:string):Promise<void>{
    const row=(await this.api.execute(document.lease,"libraryAddDocumentNote",buildLibraryAddDocumentNote({artifactId:document.resource.id,expectedVersion:document.version,expectedRevision:document.revision??"",anchor,body,requestId})))[0];
    if(!row?.saved)throw new Error("Your note was not confirmed. Retry to recover it.");
  }
  async review(document: OpenDocument): Promise<Record<string, unknown>> {
    const rows = await this.api.execute(document.lease, "libraryDocumentReview", buildLibraryDocumentReview({ artifactId: document.resource.id }));
    if (!rows[0]) throw new Error("The cluster did not return document feedback.");
    return rows[0];
  }
  async transcribe(lease:ConnectionLease,audio:ReadableStream<Uint8Array>,signal:AbortSignal,onPartial:(text:string)=>void):Promise<string>{
    return this.api.transcribe(lease,audio,signal,onPartial);
  }
  async cancelRevision(document:OpenDocument,requestId:string):Promise<void>{
    const status=await this.revision(document,requestId);
    if(typeof status.goalId!=="string")throw new Error("This revision has no work receipt.");
    await this.api.execute(document.lease,"cancelGoal",buildCancelGoal({goalId:status.goalId,reason:"Stopped document revision preparation."}));
  }
  async comment(document: OpenDocument, anchor: Record<string, unknown>, body: string, requestId: string, attachments: Record<string, unknown>[] = []): Promise<void> {
    const result = await this.api.execute(document.lease, "libraryAddDocumentComment", buildLibraryAddDocumentComment({
      artifactId: document.resource.id, expectedVersion: document.version, expectedRevision: document.revision ?? "",
      anchor, body, requestId, attachments,
    }));
    if (!result[0]?.saved) throw new Error("The cluster did not confirm this comment. Retry to recover its receipt.");
  }
  async requestRevision(document: OpenDocument, commentIds: string[], instruction: string, requestId: string): Promise<Record<string, unknown>> {
    const result = (await this.api.execute(document.lease, "libraryRequestDocumentRevision", buildLibraryRequestDocumentRevision({
      artifactId: document.resource.id, expectedVersion: document.version, expectedRevision: document.revision ?? "", commentIds, instruction, requestId,
    })))[0];
    if (!result?.runId || !result.proposal) throw new Error("The cluster did not confirm the review request. Retry to recover it.");
    return result;
  }
  async revision(document: OpenDocument, requestId: string): Promise<Record<string, unknown>> {
    const result = (await this.api.execute(document.lease, "libraryDocumentRevisionStatus", buildLibraryDocumentRevisionStatus({ requestId })))[0];
    const proposal = result?.proposal as Record<string, unknown> | undefined;
    if (!proposal || proposal.artifactId !== document.resource.id) throw new UserInputError("This revision request does not belong to the open document.");
    return result;
  }
  async modifyRevision(document: OpenDocument, requestId: string, approvalId: string, itemId: string, instruction: string, newRequestId: string): Promise<void> {
    const result = (await this.api.execute(document.lease, "libraryModifyRevisionItem", buildLibraryModifyRevisionItem({requestId, approvalId, itemId, instruction, newRequestId})))[0];
    if (result?.requestId !== newRequestId) throw new Error("The cluster did not confirm the modified request. Retry to recover it.");
  }
  async decideRevision(document: OpenDocument, requestId: string, approvalId: string, decision: "approved" | "rejected", answer?: Record<string, unknown>): Promise<void> {
    const current = await this.revision(document, requestId);
    if (current.approvalId !== approvalId) throw new UserInputError("The approval changed. Review the request again.");
    if (current.cancelRequested || current.status === "cancelled") throw new UserInputError("This review was stopped. Submit a new proposal to continue.");
    if (["succeeded", "failed"].includes(String(current.status))) throw new UserInputError("This review has finished. Refresh to see its result.");
    const result = (await this.api.execute(document.lease, "decideApproval", buildDecideApproval({ approvalId, decision, answer })))[0];
    if (result?.decision !== decision) throw new Error("The cluster did not confirm your decision. Refresh or retry to recover it.");
    if (result.resumeError) throw new UserInputError("Your decision was saved, but the job could not start. Retry to recover the same job.");
  }
  async save(document: OpenDocument, content: Uint8Array): Promise<void> {
    if (document.resource.kind === "new-email") throw new Error(NEW_EMAIL_IS_A_PAGE);
    if (isZip(document.resource.name, document.mime, document.content)) throw new UserInputError("ZIP files are downloads; they cannot be edited or extracted here.");
    if (document.kind === "campaign_template" && document.template) {
      const result = (await this.api.execute(document.lease, "campaignSaveTemplate", buildCampaignSaveTemplate({
        templateId: document.sourceId, accountId: document.template.accountId, name: document.template.name,
        content: JSON.parse(new TextDecoder("utf-8", { fatal: true }).decode(content)), expectedRevision: document.revision || "", action: "save",
      })))[0];
      if (!result?.saved || typeof result.revision !== "string") throw new Error("The cluster did not confirm the saved template revision.");
      document.revision = result.revision;
      document.template.status = "draft";
      document.composition = endedByAPerson(document.composition);
    } else if (document.kind === "file") {
      document.version = await this.api.uploadVersion(document.lease, document.resource.id, document.resource.name,
        document.mime || "application/octet-stream", content, document.version);
      document.revision = `file:${document.version}`;
    } else if (document.kind === "generated_output") {
      const body = new TextDecoder("utf-8", { fatal: true }).decode(content);
      const result = (await this.api.execute(document.lease, "editDocument", buildEditDocument({
        documentId: document.sourceId, content: body, expectedVersion: document.version, expectedRevision: document.revision, authorKind: "user",
      })))[0];
      if (!result || result.conflict) throw new UserInputError("This document changed. Compare with its latest version before saving.");
      if (Number(result.newVersion) !== document.version + 1) throw new Error("The cluster did not confirm the saved version.");
      document.version = Number(result.newVersion);
      document.revision = String(result.revision || "");
    } else throw new UserInputError("This kind of record cannot be edited as a file yet.");
    document.content = new Uint8Array(content);
  }
}
