import { DashboardLoading } from "../DashboardProvider";
import { useDashboard } from "../DashboardState";
import { BotsPage } from "../pages/BotsPage";

export function BotsRoute() {
  const { snapshot, setSnapshot } = useDashboard();
  if (!snapshot) return <DashboardLoading />;
  return (
    <BotsPage
      bots={snapshot.bots}
      accounts={snapshot.accounts}
      repos={snapshot.repos}
      onSnapshot={setSnapshot}
    />
  );
}
