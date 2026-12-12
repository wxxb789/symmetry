defmodule SymmetryControl.TestSupport.SslRequestServer do
  @moduledoc false

  @ssl_request <<8::32, 80_877_103::32>>

  @doc """
  Starts a loopback server that speaks enough of the PostgreSQL SSLRequest handshake
  to exercise client TLS options. `reply: :ssl` upgrades to TLS, `reply: :plain`
  answers `N`, and every connection reports a message to the caller.
  """
  def start(cert, key, options \\ []) do
    {:ok, listen} =
      :gen_tcp.listen(0, [:binary, packet: :raw, active: false, reuseaddr: true, ip: {127, 0, 0, 1}])

    {:ok, port} = :inet.port(listen)
    parent = self()
    reply = Keyword.get(options, :reply, :ssl)
    pid = spawn(fn -> loop(listen, parent, cert, key, reply, Keyword.get(options, :accepts, 4)) end)

    %{port: port, pid: pid, listen: listen}
  end

  def stop(%{pid: pid}) do
    Process.exit(pid, :kill)
  end

  defp loop(_listen, _parent, _cert, _key, _reply, 0), do: :ok

  defp loop(listen, parent, cert, key, reply, accepts) do
    case :gen_tcp.accept(listen, 10_000) do
      {:ok, socket} ->
        safe_handle(socket, parent, cert, key, reply)
        loop(listen, parent, cert, key, reply, accepts - 1)

      {:error, :timeout} ->
        loop(listen, parent, cert, key, reply, accepts)

      {:error, _reason} ->
        :ok
    end
  end

  defp safe_handle(socket, parent, cert, key, reply) do
    handle(socket, parent, cert, key, reply)
  rescue
    _error -> :gen_tcp.close(socket)
  end

  defp handle(socket, parent, _cert, _key, :plain) do
    case :gen_tcp.recv(socket, 8, 5_000) do
      {:ok, @ssl_request} -> :gen_tcp.send(socket, "N")
      {:ok, header} -> send(parent, {:startup, header})
      {:error, _reason} -> :ok
    end

    :gen_tcp.close(socket)
  end

  defp handle(socket, parent, cert, key, :ssl) do
    case :gen_tcp.recv(socket, 8, 5_000) do
      {:ok, @ssl_request} ->
        :gen_tcp.send(socket, "S")

        result =
          :ssl.handshake(
            socket,
            [
              certfile: cert,
              keyfile: key,
              verify: :verify_none,
              reuse_sessions: false,
              sni_fun: fn name ->
                send(parent, {:sni, to_string(name)})
                :undefined
              end,
              versions: [:"tlsv1.2", :"tlsv1.3"]
            ],
            5_000
          )

        send(parent, {:ssl_handshake, result})
        close(socket, result)

      {:ok, header} ->
        send(parent, {:startup, header})
        :gen_tcp.close(socket)

      {:error, _reason} ->
        :ok
    end
  end

  defp close(_socket, {:ok, ssl_socket}) do
    :ssl.close(ssl_socket)
  rescue
    _error -> :ok
  end

  defp close(socket, _result), do: :gen_tcp.close(socket)
end
