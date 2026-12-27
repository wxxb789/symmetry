import "@typespec/http";
import "@typespec/openapi";
using TypeSpec.Http;
using TypeSpec.OpenAPI;

namespace Symmetry.Protocol.Http.Archive;

@route("/api/v2/archive/ingest")
@post
@extension("x-producer", "daemon")
@extension("x-transition", "ingest-archive")
@extension("x-idempotency-key", "instance_id,batch_id")
@extension("x-credential", "instance_token_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 524288)
@extension("x-decompressed-body-cap-bytes", 2097152)
op ingestArchive(
  ...ProtocolHeaders,
  @header("Content-Encoding") content_encoding?: string,
  @body body: ArchiveIngestRequest,
): ArchiveIngestResponse;

@route("/api/v2/archive/search")
@post
@extension("x-producer", "mcp")
@extension("x-credential", "mcp_token")
@extension("x-idempotency", "read_only")
@extension("x-body-cap-bytes", 1048576)
op searchArchive(
  ...ProtocolHeaders,
  @query run_id?: Uuid,
  @body body: ArchiveSearchRequest,
): ArchiveSearchReceipt;

@route("/api/v2/archive/quarantine")
@post
@extension("x-producer", "browser")
@extension("x-credential", "user_session_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op quarantineArchive(
  ...ProtocolHeaders,
  @body body: ArchiveQuarantineRequest,
): ArchiveQuarantineReceipt;

@route("/api/v2/archive/dreaming/{project_id}")
@post
@extension("x-producer", "browser")
@extension("x-credential", "user_session_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op dreamArchive(
  ...ProtocolHeaders,
  @path project_id: Uuid,
  @body body: ArchiveDreamRequest,
): AcceptedArchiveDreamReceipt;

@route("/api/v2/archive/memory-notes")
@get
@extension("x-producer", "browser")
@extension("x-credential", "user_session_privileged")
@extension("x-idempotency", "read_only")
@extension("x-body-cap-bytes", 0)
op listArchiveMemoryNotes(...ProtocolHeaders): ArchiveMemoryNoteList;

@route("/api/v2/archive/memory-revisions/{revision_id}/approve")
@post
@extension("x-producer", "browser")
@extension("x-credential", "user_session_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op approveMemoryRevision(
  ...ProtocolHeaders,
  @path revision_id: Uuid,
  @body body: ArchiveMutationRequest,
): ArchiveMemoryNoteRevisionView;

@route("/api/v2/archive/memory-revisions/{revision_id}/reject")
@post
@extension("x-producer", "browser")
@extension("x-credential", "user_session_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op rejectMemoryRevision(
  ...ProtocolHeaders,
  @path revision_id: Uuid,
  @body body: ArchiveMutationRequest,
): ArchiveMemoryNoteRevisionView;

@route("/api/v2/archive/memory-notes/{note_id}/supersede")
@post
@extension("x-producer", "browser")
@extension("x-credential", "user_session_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op supersedeMemoryNote(
  ...ProtocolHeaders,
  @path note_id: Uuid,
  @body body: ArchiveMutationRequest,
): ArchiveSupersedeNoteView;

@route("/api/v2/archive/memory-notes/{note_id}/edit")
@post
@extension("x-producer", "browser")
@extension("x-credential", "user_session_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op editMemoryNote(
  ...ProtocolHeaders,
  @path note_id: Uuid,
  @body body: ArchiveMutationRequest,
): ArchiveMemoryNoteRevisionView;
