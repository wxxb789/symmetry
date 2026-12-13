defmodule SymmetryControlWeb.HarnessController do
  @moduledoc """
  Harness bundle publication, executable approvals, merge-proposal consent, and
  drift/provenance readback. Daemon routes accept only an instance token bound to
  the path instance; publication and consent accept a privileged user session.
  """

  use SymmetryControlWeb, :controller

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Harness
  alias SymmetryControlWeb.Protocol
  alias SymmetryControlWeb.WireErrors

  def current_bundle(conn, %{"instance_id" => instance_id} = params) do
    instance_read(conn, instance_id, &Harness.bundle_for_instance(&1, params))
  end

  def publish(conn, _params) do
    case Protocol.decode(conn) do
      {:ok, body} ->
        case Harness.publish(body, conn.assigns.credential) do
          {:ok, {outcome, payload}} ->
            conn
            |> put_status(if(outcome == :created, do: :created, else: :ok))
            |> json(payload)

          {:error, reason} ->
            WireErrors.respond(conn, reason)
        end

      {:error, code, message} ->
        WireErrors.error(conn, Protocol.malformed_code(code),
          status: 400,
          context: %{class: to_string(code)},
          detail: message
        )
    end
  end

  def approvals(conn, %{"instance_id" => instance_id}) do
    instance_read(conn, instance_id, &Harness.approvals/1)
  end

  def approve(conn, %{"instance_id" => instance_id}) do
    with :ok <- authorize_user(conn),
         {:ok, body} <- Protocol.decode(conn) do
      case Harness.approve(instance_id, body, conn.assigns.credential) do
        {:ok, payload} -> json(conn, payload)
        {:error, reason} -> WireErrors.respond(conn, reason)
      end
    else
      {:error, reason} ->
        WireErrors.respond(conn, reason)

      {:error, code, message} ->
        WireErrors.error(conn, Protocol.malformed_code(code),
          status: 400,
          context: %{class: to_string(code)},
          detail: message
        )
    end
  end

  def submit_proposal(conn, %{"instance_id" => instance_id}) do
    with :ok <- WireErrors.authorize_instance(conn, instance_id),
         {:ok, body} <- Protocol.decode(conn) do
      case Harness.submit_proposal(instance_id, body, conn.assigns.credential) do
        {:ok, ack} ->
          conn |> put_status(:created) |> json(ack)

        {:error, reason} ->
          WireErrors.respond(conn, reason)
      end
    else
      {:error, reason} ->
        WireErrors.respond(conn, reason)

      {:error, code, message} ->
        WireErrors.error(conn, Protocol.malformed_code(code),
          status: 400,
          context: %{class: to_string(code)},
          detail: message
        )
    end
  end

  def consent(conn, %{"proposal_id" => proposal_id}) do
    with :ok <- authorize_user(conn),
         {:ok, body} <- Protocol.decode(conn) do
      case Harness.consent(proposal_id, body, conn.assigns.credential) do
        {:ok, ack} -> json(conn, ack)
        {:error, reason} -> WireErrors.respond(conn, reason)
      end
    else
      {:error, reason} ->
        WireErrors.respond(conn, reason)

      {:error, code, message} ->
        WireErrors.error(conn, Protocol.malformed_code(code),
          status: 400,
          context: %{class: to_string(code)},
          detail: message
        )
    end
  end

  def proposal_status(conn, %{"instance_id" => instance_id, "proposal_id" => proposal_id} = params) do
    case WireErrors.authorize_instance(conn, instance_id) do
      :ok ->
        expected_sha = params["proposal_sha256"]
        admit? = params["admit"] == "true"
        attempt_id = params["attempt_id"]

        if is_binary(expected_sha) and String.trim(expected_sha) != "" do
          case Harness.proposal_status(instance_id, proposal_id, conn.assigns.credential, expected_sha,
                 admit: admit?,
                 attempt_id: attempt_id
               ) do
            {:ok, ack} -> json(conn, ack)
            {:error, reason} -> WireErrors.respond(conn, reason)
          end
        else
          WireErrors.respond(conn, :proposal_preview_mismatch)
        end

      {:error, reason} ->
        WireErrors.respond(conn, reason)
    end
  end

  def proposal_applied(conn, %{"instance_id" => instance_id, "proposal_id" => proposal_id} = params) do
    case WireErrors.authorize_instance(conn, instance_id) do
      :ok ->
        expected_sha = params["proposal_sha256"]
        attempt_id = params["attempt_id"]

        if is_binary(expected_sha) and String.trim(expected_sha) != "" do
          case Harness.mark_applied(instance_id, proposal_id, conn.assigns.credential, expected_sha, attempt_id) do
            {:ok, ack} -> json(conn, ack)
            {:error, reason} -> WireErrors.respond(conn, reason)
          end
        else
          WireErrors.respond(conn, :proposal_preview_mismatch)
        end

      {:error, reason} ->
        WireErrors.respond(conn, reason)
    end
  end

  def proposal_release_admission(conn, %{"instance_id" => instance_id, "proposal_id" => proposal_id} = params) do
    case WireErrors.authorize_instance(conn, instance_id) do
      :ok ->
        expected_sha = params["proposal_sha256"]
        attempt_id = params["attempt_id"]

        if is_binary(expected_sha) and String.trim(expected_sha) != "" do
          case Harness.release_apply_admission(
                 instance_id,
                 proposal_id,
                 conn.assigns.credential,
                 expected_sha,
                 attempt_id
               ) do
            {:ok, ack} -> json(conn, ack)
            {:error, reason} -> WireErrors.respond(conn, reason)
          end
        else
          WireErrors.respond(conn, :proposal_preview_mismatch)
        end

      {:error, reason} ->
        WireErrors.respond(conn, reason)
    end
  end

  @doc """
  Authorized browser route: the reviewing user reads drift and the exact safe
  proposal preview before consenting.
  """
  def user_drift(conn, %{"instance_id" => instance_id}) do
    case authorize_user(conn) do
      :ok ->
        case Harness.drift_for_user(instance_id, conn.assigns.credential.user_id) do
          {:ok, payload} -> json(conn, payload)
          {:error, reason} -> WireErrors.respond(conn, reason)
        end

      {:error, reason} ->
        WireErrors.respond(conn, reason)
    end
  end

  def drift(conn, %{"instance_id" => instance_id}) do
    instance_read(conn, instance_id, &Harness.drift/1)
  end

  defp instance_read(conn, instance_id, loader) do
    with :ok <- WireErrors.authorize_instance(conn, instance_id),
         {:ok, payload} <- loader.(instance_id) do
      json(conn, payload)
    else
      {:error, reason} -> WireErrors.respond(conn, reason)
    end
  end

  defp authorize_user(%{assigns: %{credential: %Credential{kind: :user_session}}}), do: :ok
  defp authorize_user(_conn), do: {:error, :unauthorized}
end
