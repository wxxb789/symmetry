defmodule SymmetryControl.DatabaseConnection do
  @moduledoc false

  @probe_timeout 2_000
  @ssl_request <<8::32, 80_877_103::32>>

  @doc """
  DBConnection `:configure` callback shared by TLS negotiation and dynamic credentials.

  Runs inside the connection process before every connect attempt, so a rotated token
  or a `prefer` server that stopped offering TLS is honored without restarting control.
  """
  @spec configure(keyword(), map()) :: keyword() | {:error, Exception.t()}
  def configure(options, %{tls: tls, auth: auth}) do
    with {:ok, options} <- apply_tls(options, tls) do
      SymmetryControl.DatabaseAuth.apply_auth(options, auth)
    end
  end

  @doc false
  def apply_tls(options, %{mode: :prefer, hostname: hostname, port: port})
      when is_binary(hostname) and is_integer(port) do
    case probe(hostname, port) do
      :unsupported -> {:ok, Keyword.put(options, :ssl, false)}
      _supported_or_unknown -> {:ok, options}
    end
  end

  def apply_tls(options, _tls), do: {:ok, options}

  defp probe(hostname, port) do
    case :gen_tcp.connect(String.to_charlist(hostname), port, [:binary, active: false], @probe_timeout) do
      {:ok, socket} ->
        try do
          with :ok <- :gen_tcp.send(socket, @ssl_request),
               {:ok, <<?S>>} <- :gen_tcp.recv(socket, 1, @probe_timeout) do
            :supported
          else
            {:ok, <<?N>>} -> :unsupported
            _other -> :unknown
          end
        after
          :gen_tcp.close(socket)
        end

      {:error, _reason} ->
        :unknown
    end
  end
end
