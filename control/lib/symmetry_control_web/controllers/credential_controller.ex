defmodule SymmetryControlWeb.CredentialController do
  @moduledoc """
  Instance-token endpoint that releases one team provider credential only for a
  live, fenced run.
  """

  use SymmetryControlWeb, :controller

  alias SymmetryControl.Credentials
  alias SymmetryControlWeb.Protocol
  alias SymmetryControlWeb.WireErrors

  def show(conn, %{"instance_id" => instance_id, "name" => name} = params) do
    case WireErrors.authorize_instance(conn, instance_id) do
      :ok ->
        fence = %{
          "run_id" => params["run_id"],
          "claim_id" => params["claim_id"],
          "generation" => params["generation"],
          "runtime_epoch" => params["runtime_epoch"]
        }

        case Credentials.fetch(instance_id, name, fence, conn.assigns.credential) do
          {:ok, credential} -> Protocol.json(conn, :ok, credential)
          {:error, reason} -> WireErrors.respond(conn, reason)
        end

      {:error, reason} ->
        WireErrors.respond(conn, reason)
    end
  end
end
