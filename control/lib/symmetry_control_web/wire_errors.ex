defmodule SymmetryControlWeb.WireErrors do
  @moduledoc """
  The single compile-time Error Catalog adapter for HTTP and Channel responses.

  Every wire error is `{"error": catalog_code, "retry": disposition, "detail"?: string,
  "context"?: object}`. Domain atoms resolve through the compiled table below; an atom
  with no table entry never reaches the wire as `inspect/1` or `Atom.to_string/1` — in
  `:test` it raises, and in production it fails closed as the catalogued `rejected` code.
  """

  import Plug.Conn

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Contracts
  alias SymmetryControlWeb.Protocol

  @catalog_file Path.join(Contracts.contracts_root(), "generated/errors.json")
  @external_resource @catalog_file
  @catalog @catalog_file |> File.read!() |> Jason.decode!() |> Map.fetch!("codes")

  @not_found ~w(
    workroom_not_found task_not_found run_not_found event_not_found thread_not_found
    switch_not_found approval_not_found command_not_found worktree_not_found
    worktree_claim_not_found relay_not_found no_runnable_request intent_not_found
    request_not_found project_not_found teammate_not_found instance_not_found
    not_found harness_status_missing receipt_not_found merge_proposal_not_found
    unknown_subscription worktree_not_registered
  )a

  @forbidden ~w(
    unauthorized unauthorized_credential_class driver_required driver_mismatch
    worktree_claim_not_owned poster_principal_required forbidden user_disabled
    group_revalidation_required group_claim_unresolved group_required
    https_required repository_mismatch instance_mismatch origin_or_csrf_rejected
  )a

  @conflict ~w(
    driver_revision_mismatch mode_generation_mismatch ownership_lost idempotency_conflict
    binding_exists binding_mismatch
    cutover_drain_active cutover_drain_inactive cutover_drain_mismatch cutover_drain_state_missing
    worktree_claimed switch_in_progress switch_already_active switch_fence_lost
    stop_not_proven stop_proof_mismatch replacement_owner_present already_applied
    already_redacted non_monotonic_covered_seq non_contiguous_covered_seq
    held_steer_unknown conflicting_disposition run_not_active turn_already_active
    turn_already_dispatched dispatch_required turn_closed turn_not_active approval_already_resolved
    approval_expired reply_not_stale not_steer_tracker room_sequence_conflict
    redaction_version_conflict covered_seq_mismatch turn_mismatch switch_identity_mismatch
    task_room_mismatch host_instance_mismatch run_already_active physical_attempts_exhausted
    relay_consent_expired relay_candidate_mismatch relay_invalid_state relay_consent_required
    seed_cut_mismatch invalid_seed_room_seq invalid_seed_receipt
    stale_redaction_version lease_expired producer_mismatch superseded review_not_ready
    review_stale not_pending not_admitted unresolved_intents execution_mode_mismatch
    execution_mode_not_gdd fresh_stages_required subject_frozen tuple_mismatch
    action_key_mismatch not_reconcilable policy_disabled head_advanced pr_not_open
    pr_is_draft provider_not_configured missing_bundle destination_immutable
    worktree_identity_conflict worktree_claim_conflict
    bundle_revision_not_found harness_bundle_missing
    artifact_not_in_bundle executable_config_change_unacknowledged
    credential_rotation_required run_fence_stale terminal_already_settled
    terminal_grace_expired chunk_seq_gap promotion_conflict instance_revoked instance_not_revoked
    version_conflict disposition_conflict revision_quarantined revision_rejected revision_superseded
    instance_kind_conflict instance_identity_mismatch enrollment_proof_reused
    enrollment_proof_superseded too_many_turns turn_quarantined run_not_writer
    batch_id_conflict project_mismatch incarnation_overflow worktree_payload_path_mismatch
  )a

  @validation ~w(
    invalid_param invalid_cursor invalid_pagination invalid_seq invalid_state
    invalid_title invalid_version invalid_action invalid_request invalid_agent_profile
    invalid_driver_revision invalid_decision invalid_plan_item invalid_plan_state
    invalid_progress invalid_receipt invalid_revision invalid_run unimplemented
    rejected duplicate_artifact_id unsafe_target_path invalid_artifacts
    artifact_digest_mismatch manifest_digest_mismatch invalid_artifact_content
    consent_required
    unproven_stop invalid_branch invalid_consented_paths invalid_workroom
    invalid_poster_authorization invalid_custody_attestation unknown_provider
    unverified_readback head_oid_mismatch invalid_chunk structured_payload_too_large
    batch_id_required invalid_timestamp invalid_digest invalid_turn ingest_rejected
    quarantine_rejected project_unresolved run_project_mismatch settlement_rejected
    credential_kind_unsupported merge_proposal_not_consented
    merge_proposal_already_decided merge_proposal_preview_mismatch recall_token_rejected
    protocol_version_mismatch unknown_event
  )a

  @bad_request ~w(
    malformed_wire_json transition_identity_mismatch empty_body missing_header
    invalid_delivery
  )a

  @unauthorized ~w(
    token_rejected login_rejected invalid_enrollment_token_class unauthenticated
    credential_expired credential_invalid credential_revoked missing_credential
    login_transaction_invalid login_transaction_consumed login_transaction_expired
    browser_binding_mismatch nonce_mismatch invalid_signature
  )a

  @too_large ~w(payload_too_large compressed_body_too_large decompressed_body_too_large)a
  @too_many ~w(enrollment_rate_limited)a
  @unavailable ~w(entra_not_configured portal_shell_not_built dream_enqueue_failed enqueue_failed search_failed)a
  @timeout ~w(search_timeout scan_timeout)a
  @server ~w(dev_login_failed)a
  @gone ~w(protocol_retired)a

  @aliases %{
    user_not_found: {403, "unauthorized"},
    not_instance: {403, "unauthorized_credential_class"},
    credential_not_found: {404, "team_credential_not_found"},
    invalid_intent: {422, "invalid_request"},
    invalid_grant: {422, "invalid_request"},
    invalid_subject: {422, "invalid_request"},
    run_required: {422, "invalid_request"},
    invalid_body: {422, "invalid_request"},
    invalid_fidelity: {422, "invalid_request"},
    invalid_outcome: {422, "invalid_request"},
    invalid_status: {422, "invalid_request"},
    invalid_steer_mode: {422, "invalid_request"},
    invalid_seeded_session: {422, "invalid_request"},
    invalid_sequence: {422, "invalid_request"},
    invalid_fence: {422, "invalid_request"},
    not_steer_command: {409, "idempotency_conflict"},
    invalid_approval_id: {422, "invalid_param"},
    invalid_turn_id: {422, "invalid_param"},
    invalid_client_msg_id: {422, "invalid_param"},
    invalid_artifact: {422, "invalid_param"},
    repository_not_found: {404, "project_not_found"},
    tracker_not_found: {404, "not_found"},
    run_not_in_room: {409, "task_room_mismatch"},
    host_instance_required: {422, "invalid_request"},
    worktree_required: {422, "invalid_request"},
    workroom_mismatch: {409, "task_room_mismatch"},
    invalid_manifest: {422, "invalid_request"},
    invalid_manifest_digest: {422, "manifest_digest_mismatch"},
    invalid_candidate_oid: {422, "invalid_request"},
    invalid_target_instance: {422, "invalid_request"},
    invalid_diff_projection: {422, "invalid_request"},
    invalid_covered_seq: {409, "covered_seq_mismatch"},
    invalid_disposition: {422, "invalid_request"},
    invalid_input: {422, "invalid_request"},
    cross_project: {409, "project_mismatch"},
    review_failed: {422, "rejected"},
    invalid_base_revision: {409, "version_conflict"},
    merging_disallowed: {422, "rejected"},
    body_read_failed: {400, "malformed_wire_json"},
    proposal_not_found: {404, "merge_proposal_not_found"},
    proposal_already_decided: {409, "merge_proposal_already_decided"},
    proposal_not_consented: {422, "merge_proposal_not_consented"},
    proposal_apply_in_flight: {409, "merge_proposal_apply_in_flight"},
    proposal_apply_not_admitted: {409, "merge_proposal_apply_not_admitted"},
    proposal_apply_attempt_required: {422, "merge_proposal_apply_attempt_required"},
    proposal_preview_mismatch: {422, "merge_proposal_preview_mismatch"},
    executable_change_unacknowledged: {409, "executable_config_change_unacknowledged"}
  }

  @status_groups [
    {404, @not_found},
    {403, @forbidden},
    {409, @conflict},
    {422, @validation},
    {400, @bad_request},
    {401, @unauthorized},
    {413, @too_large},
    {429, @too_many},
    {503, @unavailable},
    {504, @timeout},
    {500, @server},
    {410, @gone}
  ]

  @mapping Map.new(
             (
               base =
                 Enum.reduce(@status_groups, @aliases, fn {status, reasons}, acc ->
                   Enum.reduce(reasons, acc, fn reason, inner ->
                     Map.put_new(inner, reason, {status, Atom.to_string(reason)})
                   end)
                 end)

               Enum.reduce(@catalog, base, fn {code, _disposition}, acc ->
                 atom =
                   try do
                     String.to_atom(code)
                   rescue
                     ArgumentError -> nil
                   end

                 if is_atom(atom) and not is_nil(atom), do: Map.put_new(acc, atom, {422, code}), else: acc
               end)
             ),
             fn {reason, {status, code}} -> {reason, {status, code}} end
           )

  for {reason, {_status, code}} <- @mapping do
    if !Map.has_key?(@catalog, code) do
      raise CompileError,
        description:
          "WireErrors atom #{inspect(reason)} maps to uncatalogued wire code #{inspect(code)}; " <>
            "add it to contracts/spec/errors.tsp and regenerate"
    end
  end

  defmodule UncataloguedError do
    @moduledoc false

    defexception [:message]
  end

  @doc "Authorizes an instance token bound to the exact path instance_id."
  def authorize_instance(%{assigns: %{credential: %Credential{kind: :instance_token, instance_id: bound}}}, instance_id) do
    if bound == instance_id, do: :ok, else: {:error, :instance_mismatch}
  end

  def authorize_instance(_conn, _instance_id), do: {:error, :unauthorized}

  @doc "Writes a catalogued HTTP error envelope and halts the request."
  @spec error(Plug.Conn.t(), atom() | String.t(), keyword()) :: Plug.Conn.t()
  def error(conn, reason, opts \\ [])

  def error(conn, {:stale_room_seq, seq}, _opts) do
    conn
    |> Protocol.error_json(409, envelope("stale_room_seq", context: %{current_room_seq: seq}))
    |> halt()
  end

  def error(conn, {:chunk_seq_gap, expected}, _opts) do
    conn
    |> Protocol.error_json(409, envelope("chunk_seq_gap", context: %{expected_chunk_seq: expected}))
    |> halt()
  end

  def error(conn, reason, opts) do
    {status, code} = classify(reason, opts)
    envelope = envelope(code, opts)

    conn
    |> Protocol.error_json(status, envelope)
    |> halt()
  end

  @doc "Writes a `400 malformed_wire_json` envelope carrying the raw-scan or schema class."
  @spec malformed(Plug.Conn.t(), atom(), String.t()) :: Plug.Conn.t()
  def malformed(conn, code, detail) do
    bounded_detail = detail |> to_string() |> String.codepoints() |> Enum.take(4096) |> Enum.join()

    error(conn, Protocol.malformed_code(code),
      status: 400,
      context: %{class: Atom.to_string(code)},
      detail: bounded_detail
    )
  end

  @doc "Accepts a `{:ok, payload}` receipt or maps a rejection to the catalog."
  @spec respond(Plug.Conn.t(), {:ok, term()} | {:error, term()} | atom(), keyword()) :: Plug.Conn.t()
  def respond(conn, result, opts \\ [])

  def respond(conn, {:ok, payload}, opts), do: Protocol.json(conn, Keyword.get(opts, :status, :ok), payload)

  def respond(conn, {:error, reason}, opts), do: error(conn, reason, opts)
  def respond(conn, reason, opts) when is_atom(reason), do: error(conn, reason, opts)

  @doc "Structured portal form rejection with `context.field_errors`."
  @spec invalid_fields(Plug.Conn.t(), %{optional(String.t()) => String.t()}, keyword()) :: Plug.Conn.t()
  def invalid_fields(conn, field_errors, opts \\ []) when is_map(field_errors) do
    error(conn, Keyword.get(opts, :code, "invalid_request"),
      status: Keyword.get(opts, :status, 400),
      context: %{field_errors: field_errors}
    )
  end

  @doc "The Channel half: `{:error, envelope}` with the same catalog shape."
  @spec channel_error(term(), keyword()) :: {:error, map()}
  def channel_error(reason, opts \\ [])

  def channel_error({:stale_room_seq, seq}, _opts) do
    {:error, channel_envelope(envelope("stale_room_seq", context: %{current_room_seq: seq}))}
  end

  def channel_error({:chunk_seq_gap, expected}, _opts) do
    {:error, channel_envelope(envelope("chunk_seq_gap", context: %{expected_chunk_seq: expected}))}
  end

  def channel_error(reason, opts) when is_atom(reason) do
    {_status, code} = classify(reason, opts)
    {:error, channel_envelope(envelope(code, opts))}
  end

  def channel_error(code, opts) when is_binary(code), do: {:error, channel_envelope(envelope(code, opts))}

  @doc "Maps closed `EntraVerifier` rejection atoms to their wire context string."
  @spec entra_code(atom()) :: String.t()
  def entra_code(:access_token_rejected_on_browser_login), do: "access_token_rejected_on_browser_login"
  def entra_code(:authorized_party_mismatch), do: "authorized_party_mismatch"
  def entra_code(:missing_subject), do: "missing_subject"
  def entra_code(:jwks_stale), do: "jwks_stale"
  def entra_code(:token_expired), do: "token_expired"
  def entra_code(:token_invalid), do: "token_invalid"
  def entra_code(:login_rejected), do: "login_rejected"
  def entra_code(:token_not_yet_valid), do: "token_not_yet_valid"
  def entra_code(:tenant_not_allowed), do: "tenant_not_allowed"
  def entra_code(:issuer_mismatch), do: "issuer_mismatch"
  def entra_code(:audience_mismatch), do: "audience_mismatch"
  def entra_code(:unsupported_token_version), do: "unsupported_token_version"
  def entra_code(:invalid_enrollment_token_class), do: "invalid_enrollment_token_class"
  def entra_code(_reason), do: "token_rejected"

  defp channel_envelope(envelope) do
    %{error: Map.fetch!(envelope, "error"), retry: Map.fetch!(envelope, "retry")}
    |> maybe_put_atom(:detail, Map.get(envelope, "detail"))
    |> maybe_put_atom(:context, Map.get(envelope, "context"))
  end

  defp maybe_put_atom(map, _key, nil), do: map
  defp maybe_put_atom(map, key, value), do: Map.put(map, key, value)

  @doc "The HTTP status and catalog code an atom resolves to."
  @spec classify(atom() | String.t(), keyword()) :: {pos_integer(), String.t()}
  def classify(reason, opts) when is_atom(reason) do
    case Map.fetch(@mapping, reason) do
      {:ok, {status, code}} -> {Keyword.get(opts, :status, status), Keyword.get(opts, :code, code)}
      :error -> uncatalogued(reason, opts)
    end
  end

  def classify(code, opts) when is_binary(code) do
    if Map.has_key?(@catalog, code) do
      {Keyword.get(opts, :status, 422), code}
    else
      uncatalogued(code, opts)
    end
  end

  @doc "Raises for an atom with no catalog entry; used by tests to prove fail-closed mapping."
  @spec code!(atom()) :: String.t()
  def code!(reason) when is_atom(reason) do
    case Map.fetch(@mapping, reason) do
      {:ok, {_status, code}} -> code
      :error -> raise UncataloguedError, message: "no catalog entry for domain error atom #{inspect(reason)}"
    end
  end

  @doc "True when a domain atom resolves to a compiled catalog code."
  @spec catalogued?(atom()) :: boolean()
  def catalogued?(reason) when is_atom(reason), do: Map.has_key?(@mapping, reason)

  defp envelope(code, opts) do
    retry = Map.fetch!(@catalog, code)

    %{"error" => code, "retry" => retry}
    |> put_optional("detail", Keyword.get(opts, :detail))
    |> put_optional("context", Keyword.get(opts, :context))
    |> validate_envelope!()
  end

  defp put_optional(map, _key, nil), do: map
  defp put_optional(map, key, value), do: Map.put(map, key, value)

  if Mix.env() == :test do
    defp uncatalogued(reason, _opts) do
      raise UncataloguedError, message: "no catalog entry for domain error #{inspect(reason)}"
    end

    defp validate_envelope!(envelope) do
      payload = envelope |> Jason.encode!() |> Jason.decode!()

      case Contracts.validate(:wire_error, payload, SymmetryControl.Settings.contracts_dir()) do
        :ok ->
          envelope

        {:error, _code, detail} ->
          raise UncataloguedError, message: "invalid wire error envelope #{inspect(envelope)}: #{detail}"
      end
    end
  else
    defp uncatalogued(_reason, opts), do: {Keyword.get(opts, :status, 422), "rejected"}
    defp validate_envelope!(envelope), do: envelope
  end
end
