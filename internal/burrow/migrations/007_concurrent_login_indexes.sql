CREATE INDEX login_transactions_browser_request
    ON login_transactions(browser_hash, request_type, request_id);
CREATE INDEX auth_transactions_browser
    ON auth_transactions(browser_hash);
CREATE INDEX auth_transactions_user
    ON auth_transactions(user_id);
