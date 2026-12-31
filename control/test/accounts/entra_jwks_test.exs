defmodule SymmetryControl.Accounts.EntraJwksTest do
  @moduledoc """
  The JWKS cache itself, against an endpoint gated by messages.

  async: false: replaces the suite-wide `EntraJwks` and its ETS table.
  """
  use ExUnit.Case, async: false

  import SymmetryControl.TestEnv

  alias SymmetryControl.Accounts.EntraJwks
  alias SymmetryControl.Accounts.EntraVerifier
  alias SymmetryControl.EntraStub

  defmodule Endpoint do
    @behaviour Plug

    @impl true
    def init(owner), do: owner

    # Holds every request until the test sends `{:reply, status, keys}`.
    @impl true
    def call(conn, owner) do
      send(owner, {:jwks_request, self()})

      receive do
        {:reply, status, keys} ->
          conn
          |> Plug.Conn.put_resp_content_type("application/json")
          |> Plug.Conn.send_resp(status, Jason.encode!(%{"keys" => keys}))
      end
    end
  end

  setup do
    EntraStub.stop_jwks!()
    server = start_supervised!({Bandit, plug: {Endpoint, self()}, port: 0, ip: {127, 0, 0, 1}, startup_log: false})
    {:ok, {_, port}} = ThousandIsland.listener_info(server)
    %{url: "http://127.0.0.1:#{port}/jwks"}
  end

  defp start_cache(url, opts \\ []) do
    defaults = [jwks_url: url, time_interval: 0, http_max_retries_per_fetch: 0]
    start_supervised!({EntraJwks, Keyword.merge(defaults, opts)})
  end

  defp request! do
    assert_receive {:jwks_request, request}
    request
  end

  defp reply(request, status \\ 200, keys \\ EntraStub.jwks()["keys"]), do: send(request, {:reply, status, keys})

  defp verify, do: EntraVerifier.verify_id_token(EntraStub.id_token())

  # The fetch worker reports back by message; wait for the cache to have consumed it.
  defp await(cache, condition) do
    if !condition.(:sys.get_state(cache)) do
      receive do
      after
        1 -> await(cache, condition)
      end
    end
  end

  defp idle(cache), do: await(cache, &(&1.in_flight == nil))

  defp warm(cache) do
    reply(request!())
    idle(cache)
  end

  test "a cache older than the maximum key age is refreshed during verification", %{url: url} do
    warm(start_cache(url))
    EntraJwks.set_last_fetch_at(System.monotonic_time(:second) - 100_000)
    refute EntraJwks.fresh?()

    verifier = Task.async(&verify/0)
    reply(request!())

    assert {:ok, _} = Task.await(verifier)
    assert EntraJwks.fresh?()
  end

  test "a stalled fetch absorbs ticks, refreshes and misses, and recovery needs no restart", %{url: url} do
    entra = Application.fetch_env!(:symmetry_control, :entra)
    put_env(:entra, Keyword.put(entra, :jwks_refresh_timeout_ms, 20))
    cache = start_cache(url, failure_cooldown_ms: 0, miss_cooldown_ms: 0)
    stalled = request!()

    send(cache, :periodic_refresh)
    assert {:error, :no_signers_fetched} = EntraJwks.match_signer_for_kid("unknown", [])
    assert {:error, :timeout} = EntraJwks.force_refresh(20)
    assert verify() == {:error, :jwks_stale}
    :sys.get_state(cache)
    refute_received {:jwks_request, _}

    reply(stalled)
    idle(cache)
    assert {:ok, _} = verify()
    refute_received {:jwks_request, _}
  end

  test "unknown key ids cost at most one upstream fetch per cooldown", %{url: url} do
    cache = start_cache(url, miss_cooldown_ms: 60_000)
    warm(cache)

    assert {:error, :kid_does_not_match} = EntraJwks.match_signer_for_kid("missing-1", [])
    warm(cache)

    for n <- 2..5, do: assert({:error, :kid_does_not_match} = EntraJwks.match_signer_for_kid("missing-#{n}", []))
    idle(cache)
    refute_received {:jwks_request, _}
  end

  test "after a failed fetch neither misses nor forced refreshes reach upstream until the cooldown ends",
       %{url: url} do
    for cached <- [:empty, :stale] do
      cache = start_cache(url, failure_cooldown_ms: 60_000, miss_cooldown_ms: 0)

      if cached == :stale do
        warm(cache)
        EntraJwks.set_last_fetch_at(System.monotonic_time(:second) - 100_000)
        send(cache, :periodic_refresh)
      end

      reply(request!(), 503, [])
      idle(cache)

      EntraJwks.match_signer_for_kid("missing", [])
      assert EntraJwks.force_refresh() == {:error, :refresh_cooldown}, "#{cached} cache"
      idle(cache)
      refute_received {:jwks_request, _}

      stop_supervised!(EntraJwks)
    end
  end

  test "a replaced poller never publishes, and verifiers join the replacement's first fetch", %{url: url} do
    start_cache(url)
    orphaned = request!()
    stop_supervised!(EntraJwks)

    cache = start_cache(url)
    replacement = request!()
    refute EntraJwks.fresh?()

    verifiers = for _ <- 1..2, do: Task.async(&verify/0)
    await(cache, &(length(&1.waiters) == 2))
    reply(replacement)
    for verifier <- verifiers, do: assert({:ok, _} = Task.await(verifier))

    reply(orphaned, 200, [])
    idle(cache)
    assert {:ok, _} = verify()
    refute_received {:jwks_request, _}
  end

  test "a missing cache table reads as empty and not fresh" do
    assert EntraJwks.lookup_entry(:no_such_jwks_table) == :empty
    refute EntraJwks.fresh?(:no_such_jwks_table)
  end
end
