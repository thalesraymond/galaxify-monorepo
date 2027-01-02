import { DailyHistoryPage } from './pages/DailyHistoryPage'
import { DailyInsightsPage } from './pages/DailyInsightsPage'
import { DailiesListPage } from './pages/DailiesListPage'
import { EditDailyPage } from './pages/EditDailyPage'
import { NewDailyPage } from './pages/NewDailyPage'

export { DailyHistoryPage, DailyInsightsPage, DailiesListPage, EditDailyPage, NewDailyPage }
export { dailyTabs } from './navigation'
// API surface the Dashboard will compose when it renders today's Dailies.
export {
  completeDaily,
  createDaily,
  dailyHistoryQueryKey,
  dailyQueryKey,
  dailyStreaksQueryKey,
  dailyStreaksRootKey,
  dailiesQueryKey,
  deleteDaily,
  difficultiesQueryKey,
  getDaily,
  listDailyHistory,
  listDailyStreaks,
  listDailies,
  listDifficulties,
  updateDaily,
} from './api/dailyApi'
export type {
  CreateDailyInput,
  DailyHistoryFilters,
  DailyListFilters,
  DailyStreaksFilters,
  UpdateDailyInput,
} from './api/dailyApi'
// Dashboard composition: the panel is the only cross-feature export.
export { DashboardDailiesPanel } from './components/DashboardDailiesPanel'
