defmodule SymmetryControlWeb.CutoverController do
  @moduledoc """
  Operator v2 endpoints for durable selective Control drain and the authoritative
  affected-fleet inventory. Mutations require a privileged user session plus CSRF;
  reads require a privileged user session.
  """

  use SymmetryControlWeb, :controller

  alias SymmetryControl.Cutover
  alias SymmetryControlWeb.Protocol
  alias SymmetryControlWeb.WireErrors

  def show(conn, _params) do
    WireErrors.respond(conn, Cutover.drain_status(conn.assigns.credential))
  end

  def inventory(conn, _params) do
    WireErrors.respond(conn, Cutover.inventory(conn.assigns.credential))
  end

  def enter(conn, _params) do
    case Protocol.decode_optional(conn) do
      {:ok, body} ->
        case Cutover.enter_drain(conn.assigns.credential, body) do
          {:error, :invalid_request} -> WireErrors.error(conn, :invalid_request, status: 400)
          result -> WireErrors.respond(conn, result)
        end

      {:error, code, message} ->
        WireErrors.malformed(conn, code, message)
    end
  end

  def exit(conn, _params) do
    case Protocol.decode(conn) do
      {:ok, body} ->
        WireErrors.respond(conn, Cutover.exit_drain(conn.assigns.credential, body))

      {:error, code, message} ->
        WireErrors.malformed(conn, code, message)
    end
  end
end
