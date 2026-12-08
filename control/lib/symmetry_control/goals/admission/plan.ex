defmodule SymmetryControl.Goals.Admission.Plan do
  @moduledoc false

  import SymmetryControl.Goals.Internal,
    only: [
      allowed_values: 2,
      current_revision!: 1,
      lock_repository_resources!: 1,
      now: 1,
      parse_subject!: 1,
      required_map!: 2,
      required_string!: 2,
      required_uuid!: 2,
      rollback: 1,
      stamp_insert: 2,
      value: 2,
      value: 3
    ]

  alias Ecto.Changeset
  alias SymmetryControl.Goals.Admission.Completion
  alias SymmetryControl.Goals.Admission.ProviderScope
  alias SymmetryControl.Goals.PlanContracts
  alias SymmetryControl.Goals.WorkDependency
  alias SymmetryControl.Repo
  alias SymmetryControl.Workspaces.Project
  alias SymmetryControl.Workspaces.WorkItem

  @doc false
  def admit_plan_items!(goal, items, opts) do
    if !PlanContracts.plan_admission_preflight?(items, opts), do: rollback(:invalid_plan)

    keys = Enum.map(items, &required_string!(&1, :key))
    if length(keys) != MapSet.size(MapSet.new(keys)), do: rollback(:invalid_plan)
    item_ids = Map.new(keys, &{&1, Ecto.UUID.generate()})
    derived_key = PlanContracts.derived_integration_key(items)

    policy = current_revision!(goal).execution_policy || %{}
    resources = allowed_values(policy, "allowed_resource_ids")
    profiles = allowed_values(policy, "allowed_model_profiles")
    project = Repo.get(Project, goal.project_id) || rollback(:not_found)

    resources_by_id =
      items
      |> Enum.map(&required_uuid!(&1, :repository_resource_id))
      |> lock_repository_resources!()

    inserted =
      Enum.map(items, fn item ->
        item_id = Map.fetch!(item_ids, required_string!(item, :key))
        resource_id = required_uuid!(item, :repository_resource_id)
        profile = required_string!(item, :model_profile)
        acceptance = required_map!(item, :acceptance)
        resource = Map.fetch!(resources_by_id, resource_id)
        if !PlanContracts.valid_acceptance_contract?(acceptance), do: rollback(:invalid_plan)

        if !PlanContracts.acceptance_contract_matches_resource?(acceptance, resource_id),
          do: rollback(:resource_not_allowed)

        if resource.project_id != goal.project_id, do: rollback(:resource_not_allowed)
        if !(resources == [] or resource_id in resources), do: rollback(:resource_not_allowed)
        if !(profiles == [] or profile in profiles), do: rollback(:model_not_allowed)

        baseline = plan_item_baseline!(item, item_ids)

        change_target =
          ProviderScope.plan_item_change_target!(item, resource, current_revision!(goal))

        base =
          %WorkItem{id: item_id}
          |> WorkItem.changeset(%{
            project_id: goal.project_id,
            repository_resource_id: resource_id,
            title: required_string!(item, :title),
            description: optional_string(item, :description),
            status: "backlog",
            priority: "no_priority",
            position: 0,
            assignee_type: "agent",
            assignee_name: profile,
            agent_profile: profile,
            workspace: project.default_workspace,
            blocked: false
          })
          |> Changeset.apply_changes()

        base
        |> WorkItem.goal_membership_changeset(%{
          goal_id: goal.id,
          admitted_revision: goal.current_revision,
          required: value(item, :required, true),
          integration: plan_membership_integration!(item, derived_key),
          acceptance_contract: acceptance,
          baseline_subject: baseline.subject,
          baseline_dependency_id: baseline.dependency_id,
          change_target: change_target
        })
        |> stamp_insert(now(opts))
        |> Repo.insert!()
      end)

    key_to_id = item_ids

    Enum.each(items, fn item ->
      item_id = Map.fetch!(key_to_id, required_string!(item, :key))

      Enum.each(value(item, :depends_on_keys, []), fn dependency_key ->
        dependency_id = Map.get(key_to_id, dependency_key) || rollback(:invalid_plan)

        if Completion.creates_cycle?(goal.id, item_id, dependency_id),
          do: rollback(:dependency_cycle)

        %WorkDependency{}
        |> WorkDependency.changeset(%{
          goal_id: goal.id,
          work_item_id: item_id,
          depends_on_id: dependency_id
        })
        |> stamp_insert(now(opts))
        |> Repo.insert!()
      end)
    end)

    inserted
  end

  defp plan_item_baseline!(item, key_to_id) do
    case value(item, :baseline) do
      nil ->
        %{subject: nil, dependency_id: nil}

      baseline ->
        case value(baseline, :kind) do
          "subject" ->
            subject = parse_subject!(value(baseline, :subject))

            if subject["resource_id"] != required_uuid!(item, :repository_resource_id),
              do: rollback(:invalid_plan)

            %{subject: subject, dependency_id: nil}

          "dependency" ->
            item_key = required_string!(item, :key)
            dependency_key = required_string!(baseline, :key)
            dependencies = value(item, :depends_on_keys, [])

            if dependency_key == item_key or dependency_key not in dependencies,
              do: rollback(:invalid_plan)

            %{
              subject: nil,
              dependency_id: Map.get(key_to_id, dependency_key) || rollback(:invalid_plan)
            }

          _ ->
            rollback(:invalid_plan)
        end
    end
  end

  defp plan_item_integration!(item) do
    case value(item, :integration, false) do
      value when is_boolean(value) -> value
      _ -> rollback(:invalid_plan)
    end
  end

  defp plan_membership_integration!(item, derived_key) do
    explicit = plan_item_integration!(item)

    case derived_key do
      nil -> explicit
      key -> explicit or value(item, :key) == key
    end
  end

  defp optional_string(map, key), do: if(is_binary(value(map, key)), do: String.trim(value(map, key)))
end
