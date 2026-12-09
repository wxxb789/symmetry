defmodule SymmetryControlWeb.HarnessController do
  @moduledoc """
  Harness bundle publication, executable approvals, merge-proposal consent, and
  drift/provenance readback. Daemon routes accept only an instance token bound to
  the path instance; publication and consent accept a privileged user session.
  """

  use SymmetryControlWeb, :controller

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Harness
  alias SymmetryControlWeb.ContractRequest
  alias SymmetryControlWeb.WireErrors

  def current_bundle(conn, %{"instance_id" => instance_id}) do
    case authorize_instance(conn, instance_id) do
      :ok ->
        case Harness.current_bundle(instance_id) do
          {:ok, payload} -> json(conn, payload)
          {:error, reason} -> WireErrors.respond(conn, reason)
        end

      {:error, reason} ->
        WireErrors.respond(conn, reason)
    end
  end

  def publish(conn, _params) do
    case ContractRequest.decode(conn, :harness_bundle_publish) do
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
        ContractRequest.malformed(conn, code, message)
    end
  end

  def approvals(conn, %{"instance_id" => instance_id}) do
    case authorize_instance(conn, instance_id) do
      :ok ->
        case Harness.approvals(instance_id) do
          {:ok, payload} -> json(conn, payload)
          {:error, reason} -> WireErrors.respond(conn, reason)
        end

      {:error, reason} ->
        WireErrors.respond(conn, reason)
    end
  end

  def approve(conn, %{"instance_id" => instance_id}) do
    with :ok <- authorize_user(conn),
         {:ok, body} <- ContractRequest.decode(conn, :harness_approval) do
      case Harness.approve(instance_id, body, conn.assigns.credential) do
        {:ok, payload} -> json(conn, payload)
        {:error, reason} -> WireErrors.respond(conn, reason)
      end
    else
      {:error, reason} -> WireErrors.respond(conn, reason)
      {:error, code, message} -> ContractRequest.malformed(conn, code, message)
    end
  end

  def submit_proposal(conn, %{"instance_id" => instance_id}) do
    with :ok <- authorize_instance(conn, instance_id),
         {:ok, body} <- ContractRequest.decode(conn, :harness_merge_proposal) do
      case Harness.submit_proposal(instance_id, body, conn.assigns.credential) do
        {:ok, ack} ->
          conn |> put_status(:created) |> json(ack)

        {:error, reason} ->
          WireErrors.respond(conn, reason)
      end
    else
      {:error, reason} -> WireErrors.respond(conn, reason)
      {:error, code, message} -> ContractRequest.malformed(conn, code, message)
    end
  end

  def consent(conn, %{"proposal_id" => proposal_id}) do
    with :ok <- authorize_user(conn),
         {:ok, body} <- ContractRequest.decode(conn, :harness_proposal_consent) do
      case Harness.consent(proposal_id, body, conn.assigns.credential) do
        {:ok, ack} -> json(conn, ack)
        {:error, reason} -> WireErrors.respond(conn, reason)
      end
    else
      {:error, reason} -> WireErrors.respond(conn, reason)
      {:error, code, message} -> ContractRequest.malformed(conn, code, message)
    end
  end

  def drift(conn, %{"instance_id" => instance_id}) do
    case authorize_instance(conn, instance_id) do
      :ok ->
        case Harness.drift(instance_id) do
          {:ok, payload} -> json(conn, payload)
          {:error, reason} -> WireErrors.respond(conn, reason)
        end

      {:error, reason} ->
        WireErrors.respond(conn, reason)
    end
  end

  defp authorize_instance(%{assigns: %{credential: %Credential{kind: :instance_token, instance_id: bound}}}, instance_id) do
    if bound == instance_id, do: :ok, else: {:error, :instance_mismatch}
  end

  defp authorize_instance(_conn, _instance_id), do: {:error, :unauthorized}

  defp authorize_user(%{assigns: %{credential: %Credential{kind: :user_session}}}), do: :ok
  defp authorize_user(_conn), do: {:error, :unauthorized}
end
