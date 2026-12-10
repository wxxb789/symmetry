defmodule SymmetryControlWeb.FleetChannel do
  @moduledoc """
  Team-scoped advisory Phoenix Presence channel (`fleet:<team_id>`).

  Authenticated user sessions and enrolled instances may join only their own
  team's topic. Instances track their `instance_id` on join so browser Fleet
  views observe live advisory online/disconnected transitions instead of
  equating durable enrollment `status == "active"` with online connectivity.
  """

  use Phoenix.Channel

  alias SymmetryControl.Archive.Scope
  alias SymmetryControlWeb.Endpoint
  alias SymmetryControlWeb.Presence
  alias SymmetryControlWeb.UserSocket

  @revalidate_interval_ms 60_000

  @impl true
  def join("fleet:" <> team_id, _payload, socket) do
    credential = socket.assigns.credential

    with :ok <- authorize_credential_class(credential),
         :ok <- authorize_team(credential, team_id),
         :ok <- UserSocket.revalidate_transport(socket) do
      :ok = Endpoint.subscribe(UserSocket.id(socket))

      socket =
        socket
        |> assign(:team_id, team_id)
        |> assign(:revalidate_ref, Process.send_after(self(), :revalidate, @revalidate_interval_ms))

      send(self(), :after_join)
      {:ok, %{team_id: team_id, presence_state: Presence.list(socket)}, socket}
    else
      {:error, :forbidden} -> {:error, %{reason: "forbidden", error: "forbidden"}}
      {:error, reason} -> {:error, %{reason: code(reason), error: code(reason)}}
    end
  end

  @impl true
  def handle_info(:after_join, socket) do
    case socket.assigns.credential do
      %{kind: :instance_token, instance_id: instance_id} when is_binary(instance_id) ->
        {:ok, _ref} =
          Presence.track(socket, instance_id, %{
            "instance_id" => instance_id,
            "online_at" => DateTime.to_iso8601(DateTime.utc_now())
          })

      _ ->
        :ok
    end

    push(socket, "presence_state", Presence.list(socket))
    {:noreply, socket}
  end

  def handle_info(:revalidate, socket) do
    case UserSocket.revalidate_transport(socket) do
      :ok -> {:noreply, assign(socket, :revalidate_ref, Process.send_after(self(), :revalidate, @revalidate_interval_ms))}
      {:error, _reason} -> {:stop, :normal, socket}
    end
  end

  def handle_info(%Phoenix.Socket.Broadcast{event: "disconnect"}, socket) do
    {:stop, :normal, socket}
  end

  def handle_info(_message, socket), do: {:noreply, socket}

  # R2-P2-10: Explicitly admit ONLY :user_session and :instance_token credentials.
  # Lease-scoped run_token and recall_mcp_token must NEVER observe or join Fleet Presence.
  defp authorize_credential_class(%{kind: kind}) when kind in [:user_session, :instance_token], do: :ok
  defp authorize_credential_class(_credential), do: {:error, :forbidden}

  defp authorize_team(credential, team_id) do
    case Scope.team_id(credential) do
      {:ok, ^team_id} -> :ok
      _ -> {:error, :forbidden}
    end
  end

  defp code(:unauthorized), do: "unauthorized"
  defp code(:group_revalidation_required), do: "group_revalidation_required"
  defp code(:lease_expired), do: "credential_expired"
  defp code(_), do: "unauthorized"
end
