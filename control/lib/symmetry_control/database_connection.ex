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
    case probe(hostname, port, options) do
      :unsupported -> {:ok, Keyword.put(options, :ssl, false)}
      _supported_or_unknown -> {:ok, options}
    end
  end

  def apply_tls(options, _tls), do: {:ok, options}

  defp probe(hostname, port, options) do
    timeout = connect_timeout(options)
    socket_options = socket_options(options)

    if family_option?(socket_options) do
      probe_family(hostname, port, timeout, socket_options)
    else
      case probe_family(hostname, port, timeout, socket_options) do
        :unknown -> probe_family(hostname, port, timeout, socket_options ++ [:inet6])
        result -> result
      end
    end
  end

  defp probe_family(hostname, port, timeout, socket_options) do
    options = [:binary, active: false] ++ socket_options

    case :gen_tcp.connect(String.to_charlist(hostname), port, options, timeout) do
      {:ok, socket} ->
        try do
          with :ok <- :gen_tcp.send(socket, @ssl_request),
               {:ok, <<?S>>} <- :gen_tcp.recv(socket, 1, timeout) do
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

  defp connect_timeout(options) do
    case Keyword.get(options, :connect_timeout, @probe_timeout) do
      timeout when is_integer(timeout) and timeout > 0 -> timeout
      _other -> @probe_timeout
    end
  end

  defp socket_options(options) do
    case Keyword.get(options, :socket_options, []) do
      socket_options when is_list(socket_options) -> socket_options
      _other -> []
    end
  end

  defp family_option?(socket_options) do
    Enum.any?(socket_options, &(&1 in [:inet, :inet6]))
  end
end
