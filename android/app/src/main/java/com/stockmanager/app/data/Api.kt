package com.stockmanager.app.data

import kotlinx.serialization.json.Json
import okhttp3.MediaType.Companion.toMediaType
import okhttp3.OkHttpClient
import retrofit2.Retrofit
import retrofit2.converter.kotlinx.serialization.asConverterFactory
import retrofit2.http.Body
import retrofit2.http.DELETE
import retrofit2.http.GET
import retrofit2.http.POST
import retrofit2.http.Path
import retrofit2.http.Query
import java.util.concurrent.TimeUnit

interface BackendApi {
    @GET("healthz")
    suspend fun health(): Health

    @GET("api/v1/opend/state")
    suspend fun opendState(): OpendState

    @GET("api/v1/positions")
    suspend fun positions(): PositionsEnvelope

    @GET("api/v1/research/context")
    suspend fun researchContext(): ResearchContext

    @GET("api/v1/rules")
    suspend fun rules(): List<Rule>

    @POST("api/v1/rules")
    suspend fun addRule(@Body rule: Rule): Rule

    @GET("api/v1/trigger-events")
    suspend fun triggerEvents(): TriggerEventsResponse

    @POST("api/v1/trigger-events/{id}/requeue")
    suspend fun requeueTriggerEvent(@Path("id") id: String): TriggerRequeueResponse

    @GET("api/v1/analysis/tasks")
    suspend fun analysisTasks(): AnalysisTasksResponse

    @GET("api/v1/analysis/tasks/{id}")
    suspend fun analysisTask(@Path("id") id: String): AnalysisTask

    @GET("api/v1/analysis/reports/{id}")
    suspend fun analysisReport(@Path("id") id: String): AnalysisReportView

    @POST("api/v1/analysis/request")
    suspend fun requestAnalysis(@Body body: AnalysisRequestBody): AnalysisTask

    @POST("api/v1/analysis/resume")
    suspend fun resumeExecutor(@Body body: AnalysisResumeBody): AnalysisResumeResponse

    @POST("api/v1/analysis/rollback-m4b")
    suspend fun rollbackM4B(@Body body: AnalysisRollbackM4BBody): AnalysisRollbackM4BResponse

    @POST("api/v1/analysis/rollback-m5")
    suspend fun rollbackM5(@Body body: AnalysisRollbackM5Body): AnalysisRollbackM5Response

    @GET("api/v1/watchlist")
    suspend fun watchlist(): WatchlistResponse

    @POST("api/v1/watchlist/sync")
    suspend fun syncWatchlist(@Body body: EmptyJsonBody = EmptyJsonBody()): WatchlistSyncResponse

    @POST("api/v1/watchlist/items")
    suspend fun upsertWatchlistItem(@Body body: WatchlistUpsertItemBody): WatchlistUpsertItemResponse

    @DELETE("api/v1/watchlist/items/{code}")
    suspend fun deleteWatchlistItem(@Path("code") code: String): WatchlistDeleteItemResponse

    @GET("api/v1/research/scorecard")
    suspend fun researchScorecard(): ResearchScorecardResponse

    @GET("api/v1/research/theses")
    suspend fun researchTheses(
        @Query("status") status: String? = null,
        @Query("limit") limit: Int = 50,
    ): ResearchThesesResponse

    @GET("api/v1/research/forecasts")
    suspend fun researchForecasts(
        @Query("status") status: String? = null,
        @Query("code") code: String? = null,
        @Query("limit") limit: Int = 100,
    ): ResearchForecastsResponse

    @GET("api/v1/research/lessons")
    suspend fun researchLessons(
        @Query("governance_status") governanceStatus: String? = null,
        @Query("limit") limit: Int = 50,
    ): ResearchLessonsResponse

    @POST("api/v1/research/evaluations/settle")
    suspend fun settleEvaluations(@Body body: EmptyJsonBody = EmptyJsonBody()): SettleEvaluationsResponse

    @POST("api/v1/research/theses/{id}/invalidate")
    suspend fun invalidateThesis(
        @Path("id") id: String,
        @Body body: InvalidateThesisBody,
    ): InvalidateThesisResponse

    @POST("api/v1/research/lessons/{id}/approve")
    suspend fun approveLesson(
        @Path("id") id: String,
        @Body body: ApproveLessonBody,
    ): ResearchLesson
}

object ApiFactory {
    /** internal：契约测试必须使用与运行时完全相同的 Json 配置 */
    internal val json = Json { ignoreUnknownKeys = true }

    /** baseUrl 形如 http://100.x.y.z:8080/（后端的 Tailscale 地址）；token 为空时不附加鉴权头 */
    fun create(baseUrl: String, token: String): BackendApi {
        val normalized = Settings.sanitizeBaseUrl(baseUrl)
        val withSlash = if (normalized.endsWith("/")) normalized else "$normalized/"
        val safeUrl = okhttp3.HttpUrl.run { withSlash.toHttpUrlOrNull() }?.toString()
            ?: "${Settings.DEFAULT_BASE_URL}/"
        val client = OkHttpClient.Builder()
            .connectTimeout(5, TimeUnit.SECONDS)
            .readTimeout(35, TimeUnit.SECONDS)
            .apply {
                if (token.isNotEmpty()) {
                    addInterceptor { chain ->
                        chain.proceed(
                            chain.request().newBuilder()
                                .header("Authorization", "Bearer $token")
                                .build(),
                        )
                    }
                }
            }
            .build()
        return Retrofit.Builder()
            .baseUrl(safeUrl)
            .client(client)
            .addConverterFactory(json.asConverterFactory("application/json".toMediaType()))
            .build()
            .create(BackendApi::class.java)
    }
}
