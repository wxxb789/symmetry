defmodule SymmetryControl.DatabaseAuthCacheTest do
  @moduledoc "Token reuse across connection attempts. Cache keys are unique per test."
  use ExUnit.Case, async: true

  alias SymmetryControl.DatabaseAuth
  alias SymmetryControl.TokenServer

  defp auth(server, now) do
    %{
      provider: :http,
      url: server.url <> "/#{System.unique_integer([:positive])}",
      clock: fn -> :atomics.get(now, 1) end,
      refresh_margin_ms: 10_000
    }
  end

  defp clock(at) do
    now = :atomics.new(1, [])
    :atomics.put(now, 1, at)
    now
  end

  test "a token is reused until the refresh margin before expiry, then fetched again" do
    server = TokenServer.start!(token: "first", expires_in: 60)
    now = clock(1_000_000)
    auth = auth(server, now)
    token = fn -> DatabaseAuth.token(:http, auth, []) end

    assert token.() == {:ok, "first"}
    TokenServer.update(server, token: "second")
    :atomics.put(now, 1, 1_049_999)
    assert token.() == {:ok, "first"}
    :atomics.put(now, 1, 1_050_000)
    assert token.() == {:ok, "second"}
    assert length(TokenServer.requests(server)) == 2
  end

  test "an already expired token is used once and never cached" do
    server = TokenServer.start!(token: "expired", expires_in: nil, expires_on: 1)
    auth = auth(server, clock(5_000_000))

    for _ <- 1..2, do: assert(DatabaseAuth.token(:http, auth, []) == {:ok, "expired"})
    assert length(TokenServer.requests(server)) == 2
  end

  test "a cached token outlives the process that fetched it" do
    server = TokenServer.start!()
    auth = auth(server, clock(0))

    for _ <- 1..2 do
      {pid, monitor} = spawn_monitor(fn -> {:ok, _} = DatabaseAuth.token(:http, auth, []) end)
      assert_receive {:DOWN, ^monitor, :process, ^pid, :normal}
    end

    assert length(TokenServer.requests(server)) == 1
  end

  test "concurrent misses on one key call the provider once" do
    test = self()

    gate = fn _request ->
      send(test, {:provider_entered, self()})

      receive do
        :release -> :ok
      end
    end

    server = TokenServer.start!(token: "shared", on_request: gate)
    auth = auth(server, clock(0))
    first = Task.async(fn -> DatabaseAuth.token(:http, auth, []) end)
    assert_receive {:provider_entered, handler}, 5_000

    second = Task.async(fn -> DatabaseAuth.token(:http, auth, []) end)
    await_lock_wait(second.pid)
    send(handler, :release)

    assert Task.await(first) == {:ok, "shared"}
    assert Task.await(second) == {:ok, "shared"}
    assert length(TokenServer.requests(server)) == 1
  end

  # Returns once `pid` is queued on the `:global` fetch lock.
  defp await_lock_wait(pid) do
    {:current_stacktrace, stack} = Process.info(pid, :current_stacktrace)

    if !Enum.any?(stack, &match?({:global, _, _, _}, &1)) do
      receive do
      after
        1 -> await_lock_wait(pid)
      end
    end
  end
end
