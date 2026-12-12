defmodule SymmetryControl.TestSupport.ReleaseProbeRepo do
  @moduledoc false

  use Ecto.Repo,
    otp_app: :symmetry_control,
    adapter: Ecto.Adapters.Postgres
end
