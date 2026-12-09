defmodule SymmetryControlWeb.RunController do
  use SymmetryControlWeb, :controller

  alias SymmetryControl.Contracts
  alias SymmetryControl.Runs
  alias SymmetryControlWeb.ContractRequest

  def terminal(conn, %{"run_id" => run_id, "transition_id" => transition_id}) do
    case ContractRequest.decode(conn, :terminal_transition) do
      {:ok, body} ->
        case Runs.settle_terminal(run_id, transition_id, body, conn.assigns.credential) do
          {:ok, {outcome, receipt}} ->
            conn
            |> put_status(:ok)
            |> json(Map.put(receipt, "outcome", Atom.to_string(outcome)))

          {:error, reason} ->
            settlement_error(conn, reason)
        end

      {:error, code, message} ->
        ContractRequest.malformed(conn, code, message)
    end
  end

  def events(conn, %{"run_id" => run_id}) do
    body = conn.assigns[:raw_body] || ""

    with :ok <- Contracts.RawJson.scan(body),
         {:ok, payload} <- Jason.decode(body),
         {:ok, observed_room_seq} <- observed_room_seq(payload) do
      case Runs.record_progress(run_id, %{observed_room_seq: observed_room_seq}, conn.assigns.credential) do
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

  defp observed_room_seq(%{"observed_room_seq" => value}) when is_integer(value) and value >= 0, do: {:ok, value}
  defp observed_room_seq(_payload), do: {:error, :invalid_progress}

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
