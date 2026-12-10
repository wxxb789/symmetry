defmodule SymmetryControlWeb.Presence do
  @moduledoc """
  Advisory Phoenix Presence tracker for enrolled daemon instances and portal
  sessions. Presence is strictly advisory (disconnects never mutate durable
  leases, claims, or enrollment status).
  """

  use Phoenix.Presence,
    otp_app: :symmetry_control,
    pubsub_server: SymmetryControl.PubSub
end
