defmodule SymmetryControlWeb.UserSocketTransport do
  @moduledoc """
  Phoenix.Socket.Transport wrapper around `SymmetryControlWeb.UserSocket`.

  Delegates Phoenix channel multiplexing to `SymmetryControlWeb.UserSocket` while
  enforcing credential revalidation on every transport frame (including `phoenix/heartbeat`)
  and on an independent transport-level timer so even a socket that never joins a channel
  cannot outlive its credential, lease, or parent revocation.
  """

  @behaviour Phoenix.Socket.Transport

  alias SymmetryControlWeb.UserSocket

  @default_revalidate_ms 60_000
  @transport_revalidate_msg :symmetry_transport_revalidate

  @impl true
  def child_spec(opts), do: UserSocket.child_spec(opts)

  @impl true
  def drainer_spec(opts), do: UserSocket.drainer_spec(opts)

  @impl true
  def connect(map), do: UserSocket.connect(map)

  @impl true
  def init({state, socket}) do
    with {:ok, {state, socket}} <- UserSocket.init({state, socket}) do
      schedule_transport_revalidation()
      {:ok, {state, socket}}
    end
  end

  @impl true
  def handle_in(message, {_state, socket} = state_socket) do
    case UserSocket.revalidate_transport(socket) do
      :ok ->
        UserSocket.handle_in(message, state_socket)

      {:error, _reason} ->
        {:stop, {:shutdown, :credential_expired}, state_socket}
    end
  end

  @impl true
  def handle_info(@transport_revalidate_msg, {_state, socket} = state_socket) do
    case UserSocket.revalidate_transport(socket) do
      :ok ->
        schedule_transport_revalidation()
        {:ok, state_socket}

      {:error, _reason} ->
        {:stop, {:shutdown, :credential_expired}, state_socket}
    end
  end

  def handle_info(message, state_socket) do
    UserSocket.handle_info(message, state_socket)
  end

  @impl true
  def terminate(reason, state_socket), do: UserSocket.terminate(reason, state_socket)

  defp schedule_transport_revalidation do
    interval = Application.get_env(:symmetry_control, :ws_revalidate_interval_ms, @default_revalidate_ms)
    if is_integer(interval) and interval > 0, do: Process.send_after(self(), @transport_revalidate_msg, interval)
  end
end
