defmodule SymmetryControl.Webhooks do
  @moduledoc """
  Raw-body webhook verification and transactional delivery ingestion.

  - GitHub HMAC-SHA256 over cached raw bytes precedes raw-JSON scan and decode.
  - Azure DevOps Service Hook ingestion enforces HTTPS (or trusted proxy
    `x-forwarded-proto: https`, with explicit test-only loopback opt-in) BEFORE
    accepting Basic authentication, accepts documented integer OR string
    `notificationId`, reads documented PR fields directly under `resource`
    (with safe normalization), binds organization + repository fail-closed,
    and resolves live source/target refs rather than trusting `lastMergeCommit`.
  - Self-authored PR suppression triggers ONLY when BOTH a recorded
    `symmetry-action-key` (existing in `gdd_stage_intents`) AND a matching
    configured automation actor identity match the PR author.
  """

  import Ecto.Query

  alias SymmetryControl.Automation.Trigger
  alias SymmetryControl.Contracts.RawJson
  alias SymmetryControl.PrReview
  alias SymmetryControl.Repo

  @max_body_bytes 1_048_576
  @github_actions ~w(opened reopened synchronize ready_for_review)
  @azure_event_types ~w(git.pullrequest.created git.pullrequest.updated)
  @action_key_marker_regex ~r/<!--\s*symmetry-action-key:\s*([A-Za-z0-9:_-]{8,256})\s*-->/
  @oid_regex ~r/^([0-9a-f]{40}|[0-9a-f]{64})$/

  @type result :: {:ok, map()} | {:error, atom()}

  @doc "Verifies and ingests one provider webhook delivery."
  @spec ingest(atom() | String.t(), binary(), [{String.t(), String.t()}], keyword()) :: result()
  def ingest(provider, raw_body, headers, opts \\ []) when is_binary(raw_body) and is_list(headers) do
    with :ok <- bounded_body(raw_body) do
      norm_headers = Map.new(headers, fn {k, v} -> {String.downcase(k), v} end)

      case normalize_provider(provider) do
        :github -> ingest_github(raw_body, norm_headers)
        :azure_devops -> ingest_azure(raw_body, norm_headers, opts)
        nil -> {:error, :unknown_provider}
      end
    end
  end

  defp ingest_github(raw_body, headers) do
    with {:ok, event} <- header(headers, "x-github-event"),
         {:ok, hook_id} <- header(headers, "x-github-hook-id"),
         {:ok, delivery_id} <- header(headers, "x-github-delivery"),
         {:ok, signature} <- header(headers, "x-hub-signature-256"),
         {:ok, trigger} <- fetch_trigger(:github, hook_id),
         :ok <- verify_hmac(trigger, signature, raw_body),
         {:ok, payload} <- decode(raw_body),
         :ok <- verify_github_repository(trigger, payload) do
      attrs = github_attrs(event, payload, trigger)

      status =
        if is_nil(attrs) or Map.get(payload, "action") not in @github_actions do
          :ignored
        else
          :accepted
        end

      record_delivery(:github, hook_id, delivery_id, event, raw_body, trigger, status, attrs)
    end
  end

  defp ingest_azure(raw_body, headers, opts) do
    with :ok <- verify_azure_transport_security(headers, opts),
         {:ok, authorization} <- header(headers, "authorization"),
         {:ok, payload} <- decode(raw_body),
         {:ok, subscription_id} <- required_string(payload, "subscriptionId"),
         {:ok, notification_id} <- required_notification_id(payload),
         {:ok, trigger} <- fetch_trigger(:azure_devops, subscription_id),
         :ok <- verify_azure_basic(trigger, authorization),
         :ok <- verify_azure_repository(trigger, payload) do
      event_type = Map.get(payload, "eventType")
      attrs = azure_attrs(event_type, payload, trigger, notification_id)
      status = if is_nil(attrs), do: :ignored, else: :accepted

      record_delivery(
        :azure_devops,
        subscription_id,
        notification_id,
        event_type,
        raw_body,
        trigger,
        status,
        attrs
      )
    end
  end

  defp verify_azure_transport_security(headers, opts) do
    scheme = Keyword.get(opts, :scheme)
    remote_ip = Keyword.get(opts, :remote_ip)
    cfg = Application.get_env(:symmetry_control, :webhooks, [])
    trusted_proxies = Keyword.get(cfg, :trusted_proxies, [])
    allow_test_loopback? = Keyword.get(cfg, :allow_insecure_loopback, false)
    # P2-03: Never treat `remote_ip == nil` as loopback or trusted proxy, and only trust
    # `x-forwarded-proto: https` when `conn.remote_ip` matches an explicit configured CIDR/IP!
    forwarded_https? =
      trusted_proxy_peer?(remote_ip, trusted_proxies) and Map.get(headers, "x-forwarded-proto") == "https"

    loopback? = remote_ip in [{127, 0, 0, 1}, {0, 0, 0, 0, 0, 0, 0, 1}]

    cond do
      scheme == :https -> :ok
      forwarded_https? -> :ok
      allow_test_loopback? and loopback? -> :ok
      true -> {:error, :https_required}
    end
  end

  defp record_delivery(provider, subscription_id, delivery_id, event, raw_body, trigger, status, attrs) do
    row = %{
      provider: Atom.to_string(provider),
      subscription_id: subscription_id,
      delivery_id: delivery_id,
      event: event,
      payload_sha256: :crypto.hash(:sha256, raw_body),
      status: Atom.to_string(status)
    }

    Repo.transaction(fn ->
      case Repo.insert_all("webhook_deliveries", [row], on_conflict: :nothing) do
        {0, _rows} ->
          %{status: :duplicate, provider: provider, delivery_id: delivery_id, request_id: nil}

        {1, _rows} ->
          ingest_and_enqueue(provider, delivery_id, status, attrs, trigger)
      end
    end)
  end

  defp ingest_and_enqueue(_provider, delivery_id, :ignored, _attrs, _trigger) do
    %{status: :ignored, delivery_id: delivery_id, request_id: nil}
  end

  defp ingest_and_enqueue(provider, delivery_id, :accepted, attrs, trigger) do
    {kind, request} = PrReview.ingest_delivery!(attrs, trigger)
    request_id = request.id

    if kind == :created and request.state in ["pending", "unbound"] do
      job_nonce = Ecto.UUID.generate()

      case Oban.insert(PrReview.Worker.new(%{"request_id" => request_id, "job_nonce" => job_nonce})) do
        {:ok, %Oban.Job{id: nil, conflict?: true}} ->
          # A lock miss does not prove a job exists. Keep the delivery eligible for redelivery.
          Repo.rollback({:oban_insert_failed, :failed_to_acquire_lock})

        {:ok, %Oban.Job{id: job_id}} when is_integer(job_id) ->
          PrReview.bind_originating_job!(request_id, job_id, job_nonce)
          :ok

        {:error, reason} ->
          Repo.rollback({:oban_insert_failed, reason})
      end
    end

    %{
      status: :accepted,
      provider: provider,
      delivery_id: delivery_id,
      request_id: request_id,
      duplicate: kind == :duplicate
    }
  end

  defp github_attrs(event, payload, trigger) do
    pull = Map.get(payload, "pull_request")
    body = Map.get(pull || %{}, "body") || ""
    author = get_in(pull || %{}, ["user", "login"])
    repo_full_name = get_in(payload, ["repository", "full_name"])

    with "pull_request" <- event,
         %{"number" => number, "base" => %{"sha" => base_oid}, "head" => %{"sha" => head_oid}} <- pull,
         true <- is_integer(number) and valid_oid?(base_oid) and valid_oid?(head_oid),
         false <- self_authored_pr?("github", repo_full_name, number, body, author) do
      %{
        provider: "github",
        repository_id: trigger.repository_id,
        pr_number: number,
        base_oid: base_oid,
        head_oid: head_oid,
        is_draft: Map.get(pull, "draft", false) == true,
        title: truncate(Map.get(pull, "title"), 512),
        author_login: truncate(author, 256),
        html_url: truncate(Map.get(pull, "html_url"), 512),
        trigger_policy_rev: trigger.trigger_policy_rev
      }
    else
      _other -> nil
    end
  end

  # P1-11: Microsoft Azure DevOps Service Hook PR events put PR fields directly under
  # `resource`, and `lastMergeSourceCommit`/`lastMergeTargetCommit` are asynchronous
  # merge-computation fields that can be stale or absent. NEVER bind the semantic key
  # or review tuple to webhook `lastMerge*Commit`! Store an unbound delivery trigger
  # so the worker resolves live `sourceRefName`/`targetRefName` OIDs and latest iteration
  # through the authenticated Azure DevOps API before binding the semantic review tuple.
  defp azure_attrs(event_type, payload, trigger, notification_id) do
    resource = Map.get(payload, "resource") || %{}
    pull = if is_map(Map.get(resource, "pullRequest")), do: Map.get(resource, "pullRequest"), else: resource
    description = Map.get(pull, "description") || ""
    # P1-07: Use ONLY stable unique Azure principal identifiers (`uniqueName` or `id`),
    # NEVER falling back to mutable/non-unique `displayName`! Preserve BOTH `uniqueName`
    # and `id` in `actor_identities` so a GUID-granted automation actor matches self-authored
    # suppression even when `uniqueName` is also present!
    actor_identities =
      [get_in(pull, ["createdBy", "uniqueName"]), get_in(pull, ["createdBy", "id"])]
      |> Enum.filter(&(is_binary(&1) and String.trim(&1) != ""))
      |> Enum.uniq()

    author = List.first(actor_identities)
    source_ref = Map.get(pull, "sourceRefName")
    target_ref = Map.get(pull, "targetRefName")
    repo_obj = Map.get(resource, "repository") || Map.get(pull, "repository") || %{}
    repo_external_id = Map.get(repo_obj, "id")

    with true <- event_type in @azure_event_types,
         number when is_integer(number) and number >= 1 <- Map.get(pull, "pullRequestId"),
         false <- self_authored_pr?("azure_devops", repo_external_id, number, description, actor_identities) do
      %{
        provider: "azure_devops",
        repository_id: trigger.repository_id,
        pr_number: number,
        unbound: true,
        delivery_id: notification_id,
        base_oid: nil,
        head_oid: nil,
        source_ref_name: if(is_binary(source_ref), do: truncate(source_ref, 255)),
        target_ref_name: if(is_binary(target_ref), do: truncate(target_ref, 255)),
        is_draft: Map.get(pull, "isDraft", false) == true,
        title: truncate(Map.get(pull, "title"), 512),
        author_login: truncate(author, 256),
        html_url: truncate(azure_pr_url(trigger, number), 512),
        trigger_policy_rev: trigger.trigger_policy_rev
      }
    else
      _other -> nil
    end
  end

  # P2-03: Suppress ONLY when ALL FOUR hold:
  # 1. PR author matches a configured authenticated automation actor identity,
  # 2. Body contains a recorded `symmetry-action-key` matching a persisted `gdd_stage_intents`
  #    publish row that ACTUALLY ISSUED (`succeeded`/`already_issued`/`potentially_issued`/`unknown_needs_readback`), AND
  # 3. That recorded publish intent's receipt/provider matches THIS PR number and provider, AND
  # 4. The recorded destination repository AND issued actor match THIS incoming PR's exact
  #    repository and author (PR numbers are repository-scoped; never ignore destination!).
  defp self_authored_pr?(provider, incoming_repo, pr_number, body, author)
       when is_binary(provider) and is_binary(incoming_repo) and incoming_repo != "" and is_integer(pr_number) and
              is_binary(body) and (is_binary(author) or is_list(author)) do
    incoming_actors =
      author
      |> List.wrap()
      |> Enum.filter(&(is_binary(&1) and String.trim(&1) != ""))
      |> Enum.map(&(&1 |> String.trim() |> String.downcase()))
      |> Enum.uniq()

    allowed_actors =
      :symmetry_control
      |> Application.get_env(:pr_review, [])
      |> Keyword.get(:automation_actors, [])
      |> Enum.map(&(&1 |> String.trim() |> String.downcase()))

    actor_match? = Enum.any?(incoming_actors, &(&1 in allowed_actors))

    with true <- actor_match?,
         [_full, action_key] <- Regex.run(@action_key_marker_regex, body) do
      case Repo.one(
             from(g in "gdd_stage_intents",
               where:
                 g.action_key == ^action_key and g.stage == "publish" and
                   g.state in ["succeeded", "already_issued", "potentially_issued", "unknown_needs_readback"],
               select: %{state: g.state, remote_receipt: g.remote_receipt, destination: g.destination}
             )
           ) do
        nil ->
          false

        %{remote_receipt: %{"provider" => ^provider, "pr_number" => ^pr_number} = receipt, destination: dest} ->
          destination_matches_repo?(provider, dest, incoming_repo) and
            issued_actor_matches?(receipt, dest, incoming_actors)

        _other ->
          false
      end
    else
      _other -> false
    end
  end

  defp self_authored_pr?(_provider, _incoming_repo, _pr_number, _body, _author), do: false

  defp destination_matches_repo?("github", %{"provider" => "github", "repository" => repo}, incoming_repo)
       when is_binary(repo) and repo != "" do
    String.downcase(String.trim(repo)) == String.downcase(String.trim(incoming_repo))
  end

  defp destination_matches_repo?(
         "azure_devops",
         %{"provider" => "azure_devops", "repository_id" => repo_id},
         incoming_repo
       )
       when is_binary(repo_id) and repo_id != "" do
    String.downcase(String.trim(repo_id)) == String.downcase(String.trim(incoming_repo))
  end

  defp destination_matches_repo?(_provider, _dest, _incoming_repo), do: false

  defp issued_actor_matches?(receipt, dest, incoming_author) do
    # P2-03: Require a non-empty OBSERVED actor recorded on the publication receipt
    # (NEVER falling back to `destination.expected_author`!). Also verify it matches
    # destination's expected_author when present.
    observed_actor = Map.get(receipt || %{}, "actor")
    expected_author = Map.get(dest || %{}, "expected_author")

    observed_ok? =
      is_binary(observed_actor) and String.trim(observed_actor) != "" and
        String.downcase(String.trim(observed_actor)) in incoming_author

    dest_ok? =
      is_nil(expected_author) or
        (is_binary(expected_author) and
           String.downcase(String.trim(expected_author)) in incoming_author)

    observed_ok? and dest_ok?
  end

  defp azure_pr_url(%Trigger{organization: org, project_name: project}, number)
       when is_binary(org) and is_binary(project) do
    "https://dev.azure.com/#{org}/#{project}/_git/pullrequest/#{number}"
  end

  defp azure_pr_url(_trigger, _number), do: nil

  defp fetch_trigger(provider, subscription_id) do
    case Repo.one(
           from(t in Trigger,
             where:
               t.provider == ^Atom.to_string(provider) and t.subscription_id == ^subscription_id and
                 t.enabled == true
           )
         ) do
      nil -> {:error, :unknown_subscription}
      trigger -> {:ok, trigger}
    end
  end

  defp verify_hmac(%Trigger{secret_ciphertext: secret}, signature, raw_body)
       when is_binary(secret) and is_binary(signature) do
    expected = "sha256=" <> Base.encode16(:crypto.mac(:hmac, :sha256, secret, raw_body), case: :lower)
    if Plug.Crypto.secure_compare(expected, signature), do: :ok, else: {:error, :invalid_signature}
  end

  defp verify_hmac(_trigger, _signature, _raw_body), do: {:error, :invalid_signature}

  defp verify_github_repository(%Trigger{repository_id: repository_id}, payload) do
    full_name = get_in(payload, ["repository", "full_name"])

    case Repo.one(from(r in "repositories", where: r.id == type(^repository_id, :binary_id), select: r.full_name)) do
      ^full_name when is_binary(full_name) -> :ok
      _other -> {:error, :repository_mismatch}
    end
  end

  defp verify_azure_basic(%Trigger{secret_sha256: expected}, authorization)
       when is_binary(expected) and is_binary(authorization) do
    with [scheme, encoded] <- String.split(authorization, " ", parts: 2),
         true <- String.downcase(scheme) == "basic",
         {:ok, decoded} <- Base.decode64(encoded),
         [_user, password] <- String.split(decoded, ":", parts: 2),
         digest = :crypto.hash(:sha256, password),
         true <- Plug.Crypto.secure_compare(digest, expected) do
      :ok
    else
      _other -> {:error, :invalid_signature}
    end
  end

  defp verify_azure_basic(_trigger, _authorization), do: {:error, :invalid_signature}

  # P2-03: Fail closed on missing or mismatched Azure organization / repository URL!
  defp verify_azure_repository(%Trigger{repository_id: repository_id, organization: expected_org}, payload) do
    resource = Map.get(payload, "resource") || %{}
    repo_obj = Map.get(resource, "repository") || get_in(resource, ["pullRequest", "repository"]) || %{}
    external_id = Map.get(repo_obj, "id")
    remote_url = Map.get(repo_obj, "remoteUrl") || Map.get(repo_obj, "url")

    case Repo.one(from(r in "repositories", where: r.id == type(^repository_id, :binary_id), select: r.external_id)) do
      id when is_binary(id) and id == external_id ->
        if azure_org_matches?(expected_org, remote_url), do: :ok, else: {:error, :repository_mismatch}

      _other ->
        {:error, :repository_mismatch}
    end
  end

  defp azure_org_matches?(org, url) when is_binary(org) and org != "" and is_binary(url) and url != "" do
    case URI.parse(url) do
      %URI{scheme: "https", host: "dev.azure.com", path: path} when is_binary(path) ->
        path |> String.trim_leading("/") |> String.split("/", parts: 2) |> List.first() == org

      %URI{scheme: "https", host: host} when is_binary(host) ->
        # P2-03: Exact legacy Azure DevOps org hostname match (no loose prefix/suffix!).
        String.downcase(host) == String.downcase(org) <> ".visualstudio.com"

      _other ->
        false
    end
  end

  defp azure_org_matches?(_org, _url), do: false

  defp trusted_proxy_peer?(remote_ip, proxies) when is_tuple(remote_ip) and is_list(proxies) and proxies != [] do
    Enum.any?(proxies, &ip_matches_cidr?(remote_ip, &1))
  end

  defp trusted_proxy_peer?(_remote_ip, _proxies), do: false

  defp ip_matches_cidr?(remote_ip, spec) when is_binary(spec) do
    case String.split(String.trim(spec), "/", parts: 2) do
      [ip_str, prefix_str] ->
        with {:ok, net_ip} <- :inet.parse_address(String.to_charlist(ip_str)),
             {prefix, ""} <- Integer.parse(prefix_str) do
          in_cidr?(remote_ip, net_ip, prefix)
        else
          _ -> false
        end

      [ip_str] ->
        case :inet.parse_address(String.to_charlist(ip_str)) do
          {:ok, net_ip} -> remote_ip == net_ip
          _ -> false
        end
    end
  end

  defp ip_matches_cidr?(remote_ip, net_ip) when is_tuple(net_ip), do: remote_ip == net_ip
  defp ip_matches_cidr?(_remote_ip, _other), do: false

  defp in_cidr?({a1, a2, a3, a4}, {b1, b2, b3, b4}, prefix) when prefix in 0..32 do
    <<ip_bits::32>> = <<a1, a2, a3, a4>>
    <<net_bits::32>> = <<b1, b2, b3, b4>>
    shift = 32 - prefix
    Bitwise.bsr(ip_bits, shift) == Bitwise.bsr(net_bits, shift)
  end

  defp in_cidr?(ip, net, prefix) when tuple_size(ip) == 8 and tuple_size(net) == 8 and prefix in 0..128 do
    <<ip_bits::128>> = for seg <- Tuple.to_list(ip), into: <<>>, do: <<seg::16>>
    <<net_bits::128>> = for seg <- Tuple.to_list(net), into: <<>>, do: <<seg::16>>
    shift = 128 - prefix
    Bitwise.bsr(ip_bits, shift) == Bitwise.bsr(net_bits, shift)
  end

  defp in_cidr?(_ip, _net, _prefix), do: false

  defp decode(raw_body) do
    with :ok <- raw_scan(raw_body),
         {:ok, data} when is_map(data) <- Jason.decode(raw_body) do
      {:ok, data}
    else
      _other -> {:error, :malformed_wire_json}
    end
  end

  defp raw_scan(raw_body) do
    case RawJson.scan(raw_body) do
      :ok -> :ok
      {:error, _failure} -> {:error, :malformed_wire_json}
    end
  end

  defp header(headers, name) do
    case Map.get(headers, name) do
      value when is_binary(value) and value != "" -> {:ok, value}
      _other -> {:error, :missing_header}
    end
  end

  defp required_string(payload, key) do
    case Map.get(payload, key) do
      value when is_binary(value) and value != "" -> {:ok, value}
      _other -> {:error, :invalid_delivery}
    end
  end

  # Documented Azure DevOps Service Hook notificationId can be a positive integer
  # (delivery envelope) OR a non-empty string.
  defp required_notification_id(payload) do
    case Map.get(payload, "notificationId") do
      value when is_integer(value) and value >= 1 -> {:ok, Integer.to_string(value)}
      value when is_binary(value) and value != "" -> {:ok, value}
      _other -> {:error, :invalid_delivery}
    end
  end

  defp valid_oid?(oid) when is_binary(oid), do: Regex.match?(@oid_regex, oid)
  defp valid_oid?(_oid), do: false

  defp bounded_body(raw_body) when byte_size(raw_body) > @max_body_bytes, do: {:error, :payload_too_large}
  defp bounded_body(raw_body) when byte_size(raw_body) == 0, do: {:error, :empty_body}
  defp bounded_body(_raw_body), do: :ok

  defp normalize_provider(:github), do: :github
  defp normalize_provider("github"), do: :github
  defp normalize_provider(:azure_devops), do: :azure_devops
  defp normalize_provider("azure_devops"), do: :azure_devops
  defp normalize_provider(_provider), do: nil

  defp truncate(nil, _limit), do: nil
  defp truncate(value, limit) when is_binary(value), do: String.slice(value, 0, limit)
end
