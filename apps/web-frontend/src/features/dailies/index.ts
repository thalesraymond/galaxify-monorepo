import { DailyHistoryPage } from './pages/DailyHistoryPage'
import { DailyInsightsPage } from './pages/DailyInsightsPage'
import { DailiesListPage } from './pages/DailiesListPage'
import { EditDailyPage } from './pages/EditDailyPage'
import { NewDailyPage } from './pages/NewDailyPage'

export { DailyHistoryPage, DailyInsightsPage, DailiesListPage, EditDailyPage, NewDailyPage }
export { dailyTabs } from './navigation'
// API surface the Dashboard will compose when it renders today's Dailies.
export {
  browserTimeZone,
  completeDaily,
  createDaily,
  dailyConsistencyQueryKey,
  dailyConsistencyRootKey,
  dailyHistoryQueryKey,
  dailyHistoryRootKey,
  dailyQueryKey,
  dailyStreaksQueryKey,
  dailyStreaksRootKey,
  dailiesQueryKey,
  deleteDaily,
  difficultiesQueryKey,
  getDaily,
  getDailyConsistency,
  listDailyHistory,
  listDailyStreaks,
  listDailies,
  listDifficulties,
  updateDaily,
} from './api/dailyApi'
export type {
  CreateDailyInput,
  DailyConsistencyParams,
  DailyHistoryFilters,
  DailyListFilters,
  DailyStreaksFilters,
  UpdateDailyInput,
} from './api/dailyApi'
// Dashboard composition: the panel is the only cross-feature export.
export { DashboardDailiesPanel } from './components/DashboardDailiesPanel'
