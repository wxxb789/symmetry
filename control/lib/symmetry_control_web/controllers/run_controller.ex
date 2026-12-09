defmodule SymmetryControlWeb.RunController do
  use SymmetryControlWeb, :controller

  alias SymmetryControl.Contracts
  alias SymmetryControl.Runs
  alias SymmetryControlWeb.ContractRequest

  def terminal(conn, %{"run_id" => run_id, "transition_id" => transition_id}) do
    case ContractRequest.decode(conn, :terminal_transition) do
      {:ok, body} ->
        with :ok <- check_transition_identity(conn, transition_id, body) do
          respond(conn, Runs.settle_terminal(run_id, transition_id, body, conn.assigns.credential))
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

  defp progress_attrs(%{"observed_room_seq" => seq} = payload) when is_integer(seq) and seq >= 0 do
    case Map.fetch(payload, "runtime_epoch") do
      :error ->
        {:ok, %{observed_room_seq: seq}}

      {:ok, epoch} when is_integer(epoch) and epoch >= 0 ->
        {:ok, %{observed_room_seq: seq, runtime_epoch: epoch}}

      {:ok, _invalid} ->
        {:error, :invalid_progress}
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

  defp error(conn, status, code) do
    conn
    |> put_status(status)
    |> json(%{"error" => code})
  end
end
