defmodule SymmetryControlWeb.RunController do
  use SymmetryControlWeb, :controller

  import Ecto.Query

  alias SymmetryControl.Contracts
  alias SymmetryControl.Runs
  alias SymmetryControl.Workrooms
  alias SymmetryControl.Workrooms.Support
  alias SymmetryControlWeb.ContractRequest
  alias SymmetryControlWeb.WorkroomError

  def terminal(conn, %{"run_id" => run_id, "transition_id" => transition_id}) do
    case ContractRequest.decode(conn, :terminal_transition) do
      {:ok, body} ->
        with :ok <- check_transition_identity(conn, transition_id, body),
             {:ok, normalized} <- normalize_terminal_integers(conn, body) do
          respond(conn, Runs.settle_terminal(run_id, transition_id, normalized, conn.assigns.credential))
        end

      {:error, code, message} ->
        ContractRequest.malformed(conn, code, message)
    end
  end

  def events(conn, %{"run_id" => run_id}) do
    body = conn.assigns[:raw_body] || ""

    with :ok <- Contracts.RawJson.scan(body),
         {:ok, payload} <- Jason.decode(body),
         {:ok, progress_attrs} <- progress_attrs(payload) do
      case Runs.record_progress(run_id, progress_attrs, conn.assigns.credential) do
        :ok ->
          send_resp(conn, :no_content, "")

        {:error, reason} ->
          settlement_error(conn, reason)
      end
    else
      {:error, {code, message}} -> ContractRequest.malformed(conn, code, message)
      {:error, %Jason.DecodeError{} = error} -> ContractRequest.malformed(conn, :invalid_json, Exception.message(error))
      {:error, :invalid_progress} -> conn |> put_status(:bad_request) |> json(%{"error" => "invalid_progress"})
    end
  end

  defp respond(conn, {:ok, {outcome, receipt}}) do
    conn
    |> put_status(:ok)
    |> json(Map.put(receipt, "outcome", Atom.to_string(outcome)))
  end

  defp respond(conn, {:error, reason}), do: settlement_error(conn, reason)

  defp check_transition_identity(conn, path_transition_id, body) do
    headers = get_req_header(conn, "idempotency-key")

    header_valid? =
      case headers do
        [] -> true
        [single] -> single == path_transition_id
        _multiple -> false
      end

    if body["transition_id"] == path_transition_id and header_valid? do
      :ok
    else
      conn
      |> put_status(:bad_request)
      |> json(%{"error" => "transition_identity_mismatch"})
      |> halt()
    end
  end

  # JSON Schema Draft 7 (and Go/JS/Valibot) treat exact integral JSON numbers like `2.0` as
  # `type: "integer"`. Normalize integral floats on integer schema fields while rejecting any
  # fractional or out-of-range value, keeping RFC 8785 digest equivalence with integer spelling.
  defp normalize_terminal_integers(conn, body) do
    with {:ok, generation} <- exact_integer(body["generation"], 1),
         {:ok, epoch} <- exact_integer(body["runtime_epoch"], 0),
         {:ok, outcome} <- normalize_outcome_integers(body["outcome"]) do
      normalized =
        body
        |> Map.put("generation", generation)
        |> Map.put("runtime_epoch", epoch)
        |> then(fn map -> if is_nil(outcome), do: map, else: Map.put(map, "outcome", outcome) end)

      {:ok, normalized}
    else
      :error ->
        conn
        |> put_status(:bad_request)
        |> json(%{"error" => "malformed_wire_json", "code" => "schema_invalid"})
        |> halt()
    end
  end

  defp normalize_outcome_integers(nil), do: {:ok, nil}

  defp normalize_outcome_integers(%{"exit_code" => code} = outcome) do
    case exact_integer(code, -9_007_199_254_740_991) do
      {:ok, normalized_code} -> {:ok, Map.put(outcome, "exit_code", normalized_code)}
      :error -> :error
    end
  end

  defp normalize_outcome_integers(outcome) when is_map(outcome), do: {:ok, outcome}
  defp normalize_outcome_integers(_outcome), do: :error

  defp exact_integer(value, min) when is_integer(value) and value >= min and value <= 9_007_199_254_740_991 do
    {:ok, value}
  end

  defp exact_integer(value, min) when is_float(value) do
    truncated = trunc(value)

    if truncated == value and truncated >= min and truncated <= 9_007_199_254_740_991 do
      {:ok, truncated}
    else
      :error
    end
  end

  defp exact_integer(_value, _min), do: :error

  def stop_proof(conn, %{"switch_id" => switch_id}) do
    case ContractRequest.decode(conn, :receipts) do
      {:ok, %{"schema_version" => "symmetry.v2.switch_receipt"} = body} ->
        respond_receipt(conn, Runs.record_stop_proof(switch_id, body, conn.assigns.credential))

      {:ok, _wrong_variant} ->
        error(conn, :bad_request, "invalid_receipt")

      {:error, code, message} ->
        ContractRequest.malformed(conn, code, message)
    end
  end

  def effect_receipt(conn, %{"action_key" => action_key}) do
    case ContractRequest.decode_map(conn) do
      {:ok, %{"schema_version" => "symmetry.v2.gdd_publication_result"}} ->
        case ContractRequest.decode(conn, :gdd_publication_result) do
          {:ok, body} ->
            respond_receipt(conn, Runs.record_effect_receipt(action_key, body, conn.assigns.credential))

          {:error, code, message} ->
            ContractRequest.malformed(conn, code, message)
        end

      {:ok, %{"schema_version" => "symmetry.v2.gdd_stage_receipt"}} ->
        case ContractRequest.decode(conn, :receipts) do
          {:ok, body} ->
            respond_receipt(conn, Runs.record_effect_receipt(action_key, body, conn.assigns.credential))

          {:error, code, message} ->
            ContractRequest.malformed(conn, code, message)
        end

      {:ok, _wrong_variant} ->
        error(conn, :bad_request, "invalid_receipt")

      {:error, code, message} ->
        ContractRequest.malformed(conn, code, message)
    end
  end

  defp respond_receipt(conn, {:ok, {_outcome, receipt}}) do
    conn |> put_status(:ok) |> json(receipt)
  end

  defp respond_receipt(conn, {:error, :receipt_not_found}), do: error(conn, :not_found, "receipt_not_found")
  defp respond_receipt(conn, {:error, :unauthorized}), do: error(conn, :forbidden, "unauthorized_credential_class")
  defp respond_receipt(conn, {:error, :idempotency_conflict}), do: error(conn, :conflict, "idempotency_conflict")
  defp respond_receipt(conn, {:error, :ownership_lost}), do: error(conn, :conflict, "ownership_lost")
  defp respond_receipt(conn, {:error, :invalid_receipt}), do: error(conn, :bad_request, "invalid_receipt")

  defp respond_receipt(conn, {:error, :unverified_readback}),
    do: error(conn, :unprocessable_entity, "unverified_readback")

  defp respond_receipt(conn, {:error, :head_oid_mismatch}), do: error(conn, :unprocessable_entity, "head_oid_mismatch")

  defp progress_attrs(%{"observed_room_seq" => seq, "runtime_epoch" => epoch}) do
    with {:ok, norm_seq} <- exact_integer(seq, 0),
         {:ok, norm_epoch} <- exact_integer(epoch, 0) do
      {:ok, %{observed_room_seq: norm_seq, runtime_epoch: norm_epoch}}
    else
      :error -> {:error, :invalid_progress}
    end
  end

  defp progress_attrs(_payload), do: {:error, :invalid_progress}

  defp settlement_error(conn, :run_not_found), do: error(conn, :not_found, "run_not_found")
  defp settlement_error(conn, :unauthorized), do: error(conn, :forbidden, "unauthorized_credential_class")

  defp settlement_error(conn, reason)
       when reason in [
              :ownership_lost,
              :idempotency_conflict,
              :terminal_already_settled,
              :terminal_grace_expired,
              :lease_expired
            ] do
    error(conn, :conflict, Atom.to_string(reason))
  end

  defp settlement_error(conn, _reason), do: error(conn, :unprocessable_entity, "settlement_rejected")

  def start_turn(conn, %{"run_id" => run_id}) do
    with_body(conn, fn body ->
      run_id
      |> Workrooms.start_turn(conn.assigns.credential, %{
        turn_id: body["turn_id"],
        steer_mode: body["steer_mode"],
        seed_room_seq: body["seed_room_seq"],
        seed_receipt: body["seed_receipt"],
        redaction_version: body["redaction_version"],
        dispatch_only: body["dispatch_only"] == true,
        runtime_epoch: body["runtime_epoch"],
        claim_id: body["claim_id"],
        generation: body["generation"]
      })
      |> then(&WorkroomError.respond(conn, &1))
    end)
  end

  def steer_applied(conn, %{"run_id" => run_id, "command_id" => command_id}) do
    with_body(conn, fn body ->
      run_id
      |> Workrooms.ack_steer_applied(command_id, conn.assigns.credential, %{
        turn_id: body["turn_id"],
        covered_room_seq: body["covered_room_seq"],
        runtime_epoch: body["runtime_epoch"],
        claim_id: body["claim_id"],
        generation: body["generation"]
      })
      |> then(&WorkroomError.respond(conn, &1))
    end)
  end

  def steer_unapplied(conn, %{"run_id" => run_id, "command_id" => command_id}) do
    with_body(conn, fn body ->
      run_id
      |> Workrooms.resolve_unapplied_steer(command_id, conn.assigns.credential, %{
        turn_id: body["turn_id"],
        status: body["status"],
        runtime_epoch: body["runtime_epoch"],
        claim_id: body["claim_id"],
        generation: body["generation"]
      })
      |> then(&WorkroomError.respond(conn, &1))
    end)
  end

  def room_message(conn, %{"run_id" => run_id}) do
    with_body(conn, fn body ->
      case run_id
           |> run_workroom!(body["workroom_id"])
           |> Workrooms.publish_reply(run_id, conn.assigns.credential, %{
             turn_id: body["turn_id"],
             body: body["body"],
             silence_intent: body["silence_intent"],
             claim_id: body["claim_id"],
             generation: body["generation"],
             thread_id: body["thread_id"],
             mutated_files: body["mutated_files"],
             mutated_paths: body["mutated_paths"],
             before_head: body["before_head"],
             after_head: body["after_head"],
             before_status_sha256: body["before_status_sha256"],
             after_status_sha256: body["after_status_sha256"],
             before_content_sha256: body["before_content_sha256"],
             after_content_sha256: body["after_content_sha256"],
             mutating_tools: body["mutating_tools"],
             mutation_evidence_status: body["mutation_evidence_status"],
             observed_native_session_id: body["observed_native_session_id"],
             workspace_display: body["workspace_display"]
           }) do
        {:ok, receipt} ->
          conn
          |> put_status(:ok)
          |> json(%{
            "silent" => Map.get(receipt, :silent, false),
            "seq" => receipt.seq,
            "event" => receipt.event,
            "wakeups" => receipt.wakeups,
            "room_seq" => receipt.room_seq
          })

        {:error, reason} ->
          WorkroomError.error(conn, reason)
      end
    end)
  end

  def room_held_draft(conn, %{"run_id" => run_id}) do
    with_body(conn, fn body ->
      run_id
      |> run_workroom!(body["workroom_id"])
      |> Workrooms.hold_stale_reply(run_id, conn.assigns.credential, %{
        turn_id: body["turn_id"],
        body: body["body"],
        observed_room_seq: body["observed_room_seq"],
        claim_id: body["claim_id"],
        generation: body["generation"],
        observed_native_session_id: body["observed_native_session_id"],
        workspace_display: body["workspace_display"]
      })
      |> then(&WorkroomError.respond(conn, &1))
    end)
  end

  def request_approval(conn, %{"run_id" => run_id}) do
    with_body(conn, fn body ->
      case run_id
           |> run_workroom!(body["workroom_id"])
           |> Workrooms.request_approval(
             run_id,
             conn.assigns.credential,
             %{
               turn_id: body["turn_id"],
               approval_id: body["approval_id"],
               payload: body["payload"]
             }
           ) do
        {:ok, receipt} -> conn |> put_status(:ok) |> json(receipt)
        {:error, reason} -> WorkroomError.error(conn, reason)
      end
    end)
  end

  defp run_workroom!(_run_id, workroom_id) when is_binary(workroom_id), do: workroom_id

  defp run_workroom!(run_id, _missing) do
    from(r in "runs",
      join: e in "execution_requests",
      on: e.id == r.execution_request_id,
      where: r.id == type(^Support.uuid!(run_id), :binary_id),
      select: e.workroom_id
    )
    |> SymmetryControl.Repo.one()
    |> Support.uuid_string()
  end

  defp with_body(conn, fun) do
    case ContractRequest.decode_map(conn) do
      {:ok, body} -> fun.(body)
      {:error, code, message} -> ContractRequest.malformed(conn, code, message)
    end
  end

  defp error(conn, status, code) do
    conn
    |> put_status(status)
    |> json(%{"error" => code})
  end
end
